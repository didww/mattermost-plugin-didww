// Package api serves the plugin's HTTP routes under /plugins/{plugin_id}: DIDWW webhooks and
// the interactive-button callback for number purchases.
package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/gorilla/mux"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/pluginapi/experimental/bot/logger"

	"github.com/didww/mattermost-plugin-didww/server/calls"
	"github.com/didww/mattermost-plugin-didww/server/sms"
)

const (
	// maxAPIBodyBytes bounds requests from Mattermost clients.
	maxAPIBodyBytes = 64 << 10
	// maxWebhookBodyBytes bounds webhook bodies as sent; a CDR batch holds up to 1,000 records.
	maxWebhookBodyBytes = 8 << 20
	// maxDecodedBodyBytes bounds a gzip-compressed body after decompression.
	maxDecodedBodyBytes = 16 << 20
	// maxEventsPerRequest matches DIDWW's CDR batch size.
	maxEventsPerRequest = 1000
	// maxSMSTextBytes is far above any concatenated SMS; anything longer is not from DIDWW.
	maxSMSTextBytes = 16 << 10
)

// InboundSMS handles SMS delivered by DIDWW.
type InboundSMS interface {
	HandleInbound(msg sms.Inbound) error
}

// CallEvents handles call events and CDRs.
type CallEvents interface {
	Handle(ev calls.Event) error
}

// BuyConfirmer completes purchases confirmed with an interactive button and returns the text
// that replaces the confirmation prompt.
type BuyConfirmer interface {
	ConfirmBuy(c *plugin.Context, userID, token, action string) string
}

// Handler routes the requests the server forwards to the plugin's ServeHTTP hook.
type Handler struct {
	pluginAPI     plugin.API
	sms           InboundSMS
	calls         CallEvents
	buys          BuyConfirmer
	webhookSecret func() string
	router        *mux.Router

	// lastAuthWarn is when a rejected webhook call was last logged, in Unix nanoseconds.
	lastAuthWarn atomic.Int64
}

// NewHandler reads webhookSecret on every request, so a changed setting applies without reactivating the plugin.
func NewHandler(pluginAPI plugin.API, smsService InboundSMS, callService CallEvents, buys BuyConfirmer, webhookSecret func() string) *Handler {
	h := &Handler{pluginAPI: pluginAPI, sms: smsService, calls: callService, buys: buys, webhookSecret: webhookSecret}
	h.router = h.initRouter()
	return h
}

func (h *Handler) initRouter() *mux.Router {
	router := mux.NewRouter()

	// The Mattermost server forwards plugin requests without the panic recovery,
	// body size limit, or security headers it applies to its own REST API.
	// logRequests comes first so it records the 500 written by recoverPanic.
	router.Use(h.logRequests, h.recoverPanic, setSecurityHeaders)

	// DIDWW has no Mattermost session, so webhooks prove themselves with the shared secret.
	webhooks := router.PathPrefix("/webhook").Subrouter()
	webhooks.Use(limitRequestBody(maxWebhookBodyBytes), h.webhookSecretRequired)
	webhooks.HandleFunc("/sms", h.handleSMS).Methods(http.MethodPost, http.MethodPut)
	webhooks.HandleFunc("/call-events", h.handleCallEvents).Methods(http.MethodPost)
	webhooks.HandleFunc("/cdr", h.handleCallEvents).Methods(http.MethodPost)

	apiRouter := router.PathPrefix("/api/v1").Subrouter()
	apiRouter.Use(limitRequestBody(maxAPIBodyBytes), h.MattermostAuthorizationRequired)
	apiRouter.HandleFunc("/actions/buy", h.handleBuyAction).Methods(http.MethodPost)

	return router
}

// ServeHTTP has the plugin hook's signature; the plugin's ServeHTTP passes its arguments straight through.
func (h *Handler) ServeHTTP(c *plugin.Context, w http.ResponseWriter, r *http.Request) {
	h.router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), pluginContextKey{}, c)))
}

var errBodyTooLarge = errors.New("body too large")

// readBody returns the request body, decompressing it if DIDWW sent it gzip-encoded.
func readBody(r *http.Request) ([]byte, error) {
	var reader io.Reader = r.Body
	if strings.Contains(strings.ToLower(r.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	}
	body, err := io.ReadAll(io.LimitReader(reader, maxDecodedBodyBytes+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, errBodyTooLarge
		}
		return nil, err
	}
	if len(body) > maxDecodedBodyBytes {
		return nil, errBodyTooLarge
	}
	return body, nil
}

func writeBodyError(w http.ResponseWriter, r *http.Request, err error) {
	requestLogger(r).Warnf("Rejected a webhook call from DIDWW: the body is too large or can't be read")
	if errors.Is(err, errBodyTooLarge) {
		writeError(w, r, http.StatusRequestEntityTooLarge, "Request body too large", nil)
		return
	}
	writeError(w, r, http.StatusBadRequest, "Unreadable request body", nil)
}

func (h *Handler) handleSMS(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r)
	if err != nil {
		writeBodyError(w, r, err)
		return
	}
	msg, err := parseInboundSMS(r.Header.Get("Content-Type"), body, r.URL.Query())
	if err != nil {
		// DIDWW retries a rejected SMS for an hour and then drops it, so an admin has to see
		// this. The parse error isn't logged, since it can quote the message.
		requestLogger(r).With(logger.LogContext{
			"content_type": r.Header.Get("Content-Type"),
			"body_bytes":   len(body),
		}).Warnf("Rejected an inbound SMS: SMS_SRC_ADDR, SMS_DST_ADDR or the text is missing or malformed. Check the body of the SMS HTTP IN trunk in DIDWW.")
		writeError(w, r, http.StatusBadRequest, "Request must include SMS_SRC_ADDR, SMS_DST_ADDR and SMS_TEXT or SMS_TEXT_BASE64_ENCODED", nil)
		return
	}

	err = h.sms.HandleInbound(msg)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, sms.ErrNoRoute):
		// Retrying won't help until an admin maps the number, so acknowledge the delivery.
		requestLogger(r).Warnf("Dropped an inbound SMS for a number that isn't mapped to a channel. Map it with /didww map.")
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, sms.ErrInvalid):
		requestLogger(r).Warnf("Rejected an inbound SMS: its source or destination isn't a valid number or sender name")
		writeError(w, r, http.StatusBadRequest, "Invalid phone number", nil)
	default:
		// A non-2xx answer makes DIDWW retry the delivery for up to an hour.
		writeError(w, r, http.StatusInternalServerError, "Failed to post the SMS", err)
	}
}

// parseInboundSMS reads the SMS_* fields DIDWW substitutes into the trunk's request. The body
// format is chosen in the trunk settings (JSON, URL-encoded, multipart or raw), and fields can
// also be sent as query parameters, so all of them are accepted. Keys are case-insensitive.
func parseInboundSMS(contentType string, body []byte, query url.Values) (sms.Inbound, error) {
	fields := map[string]string{}
	set := func(key, value string) {
		key = strings.ToUpper(strings.TrimSpace(key))
		if _, exists := fields[key]; !exists {
			fields[key] = value
		}
	}

	mediaType, params, _ := mime.ParseMediaType(contentType)
	trimmed := bytes.TrimSpace(body)
	switch {
	case mediaType == "multipart/form-data":
		reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		form, err := reader.ReadForm(maxDecodedBodyBytes)
		if err != nil {
			return sms.Inbound{}, err
		}
		defer func() { _ = form.RemoveAll() }()
		for key, values := range form.Value {
			if len(values) > 0 {
				set(key, values[0])
			}
		}
	case len(trimmed) > 0 && trimmed[0] == '{':
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return sms.Inbound{}, err
		}
		for key, value := range obj {
			switch v := value.(type) {
			case string:
				set(key, v)
			case json.Number, float64:
				b, _ := json.Marshal(v)
				set(key, string(b))
			}
		}
	case len(trimmed) > 0:
		values, err := url.ParseQuery(string(trimmed))
		if err != nil {
			return sms.Inbound{}, err
		}
		for key, v := range values {
			if len(v) > 0 {
				set(key, v[0])
			}
		}
	}
	for key, v := range query {
		if len(v) > 0 {
			set(key, v[0])
		}
	}

	text, hasText := fields["SMS_TEXT"]
	if encoded := fields["SMS_TEXT_BASE64_ENCODED"]; encoded != "" {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return sms.Inbound{}, err
		}
		text, hasText = string(decoded), true
	}

	msg := sms.Inbound{
		ID:   fields["SMS_UUID"],
		From: fields["SMS_SRC_ADDR"],
		To:   fields["SMS_DST_ADDR"],
		Text: text,
	}
	if msg.From == "" || msg.To == "" || !hasText || len(msg.ID) > 128 || len(text) > maxSMSTextBytes || !utf8.ValidString(text) {
		return sms.Inbound{}, errors.New("missing or invalid SMS fields")
	}
	return msg, nil
}

// handleCallEvents accepts Voice IN Call Events (one JSON object per request) and CDR
// streaming batches (newline-separated JSON objects).
func (h *Handler) handleCallEvents(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r)
	if err != nil {
		writeBodyError(w, r, err)
		return
	}
	events, err := parseEvents(body)
	if err != nil {
		requestLogger(r).Warnf("Rejected call events from DIDWW: the body isn't a JSON event or a batch of up to %d", maxEventsPerRequest)
		writeError(w, r, http.StatusBadRequest, "Request must contain JSON call events", nil)
		return
	}

	var failed error
	for _, ev := range events {
		if err := h.calls.Handle(ev); err != nil {
			failed = err
		}
	}
	if failed != nil {
		writeError(w, r, http.StatusInternalServerError, "Failed to process call events", failed)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseEvents(body []byte) ([]calls.Event, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	var events []calls.Event
	for {
		var ev calls.Event
		err := decoder.Decode(&ev)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(events) == maxEventsPerRequest {
			return nil, errors.New("too many events")
		}
		events = append(events, ev)
	}
	if len(events) == 0 {
		return nil, errors.New("no events")
	}
	return events, nil
}

func (h *Handler) handleBuyAction(w http.ResponseWriter, r *http.Request) {
	var req model.PostActionIntegrationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "Invalid request", nil)
		return
	}
	token, _ := req.Context["token"].(string)
	action, _ := req.Context["action"].(string)

	// The acting user comes from the authenticated header, never from the request body.
	userID := r.Header.Get("Mattermost-User-ID")
	message := h.buys.ConfirmBuy(pluginContext(r), userID, token, action)

	// The confirmation is an ephemeral post, which exists only in the user's client, so the
	// server can't apply an Update to it ("unable to get the post"). Replace it in place for
	// that user instead; the buttons go away with it.
	if model.IsValidId(req.PostId) && model.IsValidId(req.ChannelId) {
		h.pluginAPI.UpdateEphemeralPost(userID, &model.Post{Id: req.PostId, UserId: userID, ChannelId: req.ChannelId, Message: message, CreateAt: model.GetMillis()})
		writeJSON(w, r, http.StatusOK, &model.PostActionIntegrationResponse{})
		return
	}
	writeJSON(w, r, http.StatusOK, &model.PostActionIntegrationResponse{EphemeralText: message})
}
