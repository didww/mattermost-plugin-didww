package api

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/plugin/plugintest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/didww/mattermost-plugin-didww/server/calls"
	"github.com/didww/mattermost-plugin-didww/server/sms"
)

const secret = "s3cret"

// quietAPI discards the request logger's output; plugintest.API can't match its variadic fields.
type quietAPI struct{ *plugintest.API }

func (quietAPI) LogDebug(string, ...any) {}
func (quietAPI) LogInfo(string, ...any)  {}
func (quietAPI) LogWarn(string, ...any)  {}
func (quietAPI) LogError(string, ...any) {}

type fakeSMS struct {
	got []sms.Inbound
	err error
}

func (f *fakeSMS) HandleInbound(msg sms.Inbound) error {
	f.got = append(f.got, msg)
	return f.err
}

type fakeCalls struct {
	got []calls.Event
	err error
}

func (f *fakeCalls) Handle(ev calls.Event) error {
	f.got = append(f.got, ev)
	return f.err
}

type fakeBuys struct {
	userID, token, action string
}

func (f *fakeBuys) ConfirmBuy(_ *plugin.Context, userID, token, action string) string {
	f.userID, f.token, f.action = userID, token, action
	return "done"
}

type testEnv struct {
	api     *plugintest.API
	handler *Handler
	sms     *fakeSMS
	calls   *fakeCalls
	buys    *fakeBuys
	secret  string
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	e := &testEnv{api: &plugintest.API{}, sms: &fakeSMS{}, calls: &fakeCalls{}, buys: &fakeBuys{}, secret: secret}
	e.handler = NewHandler(quietAPI{e.api}, e.sms, e.calls, e.buys, func() string { return e.secret })
	t.Cleanup(func() { e.api.AssertExpectations(t) })
	return e
}

func (e *testEnv) do(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(&plugin.Context{}, w, r)
	return w
}

func webhook(method, path, contentType string, body []byte) *http.Request {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	r.Header.Set(webhookAuthHeader, secret)
	return r
}

func TestWebhookAuth(t *testing.T) {
	body := []byte(`{"SMS_SRC_ADDR":"1","SMS_DST_ADDR":"2","SMS_TEXT":"x"}`)
	for _, path := range []string{"/webhook/sms", "/webhook/call-events", "/webhook/cdr"} {
		t.Run(path, func(t *testing.T) {
			e := newEnv(t)

			r := webhook(http.MethodPost, path, "application/json", body)
			r.Header.Del(webhookAuthHeader)
			assert.Equal(t, http.StatusUnauthorized, e.do(r).Code, "missing secret")

			r = webhook(http.MethodPost, path, "application/json", body)
			r.Header.Set(webhookAuthHeader, "wrong")
			assert.Equal(t, http.StatusUnauthorized, e.do(r).Code, "wrong secret")

			e.secret = ""
			r = webhook(http.MethodPost, path, "application/json", body)
			r.Header.Set(webhookAuthHeader, "")
			assert.Equal(t, http.StatusUnauthorized, e.do(r).Code, "unset secret")

			assert.Empty(t, e.sms.got)
			assert.Empty(t, e.calls.got)
		})
	}
}

// warnRecorder keeps the warnings the handler logs.
type warnRecorder struct {
	quietAPI
	warns []string
}

func (w *warnRecorder) LogWarn(msg string, _ ...any) { w.warns = append(w.warns, msg) }

func TestRejectedWebhooksAreLogged(t *testing.T) {
	newHandler := func(secret string, smsErr error) (*Handler, *warnRecorder) {
		rec := &warnRecorder{quietAPI: quietAPI{&plugintest.API{}}}
		return NewHandler(rec, &fakeSMS{err: smsErr}, &fakeCalls{}, &fakeBuys{}, func() string { return secret }), rec
	}
	do := func(h *Handler, r *http.Request) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(&plugin.Context{}, w, r)
		return w.Code
	}
	valid := []byte(`{"SMS_SRC_ADDR":"1555","SMS_DST_ADDR":"12125551234","SMS_TEXT":"x"}`)

	t.Run("wrong secret, once a minute", func(t *testing.T) {
		h, rec := newHandler(secret, nil)
		for range 3 {
			r := webhook(http.MethodPost, "/webhook/sms", "application/json", valid)
			r.Header.Set(webhookAuthHeader, "wrong")
			require.Equal(t, http.StatusUnauthorized, do(h, r))
		}
		require.Len(t, rec.warns, 1)
		assert.Contains(t, rec.warns[0], "missing or wrong "+webhookAuthHeader)
		assert.NotContains(t, rec.warns[0], secret)
	})

	t.Run("unset secret", func(t *testing.T) {
		h, rec := newHandler("", nil)
		require.Equal(t, http.StatusUnauthorized, do(h, webhook(http.MethodPost, "/webhook/sms", "application/json", valid)))
		require.Len(t, rec.warns, 1)
		assert.Contains(t, rec.warns[0], "secret isn't set")
	})

	t.Run("malformed SMS, without its content", func(t *testing.T) {
		h, rec := newHandler(secret, nil)
		body := []byte(`{"SMS_SRC_ADDR":"1555","SMS_TEXT_BASE64_ENCODED":"private text"}`)
		require.Equal(t, http.StatusBadRequest, do(h, webhook(http.MethodPost, "/webhook/sms", "application/json", body)))
		require.Len(t, rec.warns, 1)
		assert.Contains(t, rec.warns[0], "Rejected an inbound SMS")
		assert.NotContains(t, rec.warns[0], "private")
	})

	t.Run("invalid number", func(t *testing.T) {
		h, rec := newHandler(secret, sms.ErrInvalid)
		require.Equal(t, http.StatusBadRequest, do(h, webhook(http.MethodPost, "/webhook/sms", "application/json", valid)))
		require.Len(t, rec.warns, 1)
	})

	t.Run("malformed call events", func(t *testing.T) {
		h, rec := newHandler(secret, nil)
		require.Equal(t, http.StatusBadRequest, do(h, webhook(http.MethodPost, "/webhook/call-events", "application/json", []byte("nope"))))
		require.Len(t, rec.warns, 1)
	})

	t.Run("accepted deliveries are quiet", func(t *testing.T) {
		h, rec := newHandler(secret, nil)
		require.Equal(t, http.StatusNoContent, do(h, webhook(http.MethodPost, "/webhook/sms", "application/json", valid)))
		assert.Empty(t, rec.warns)
	})
}

func TestSMSWebhookFormats(t *testing.T) {
	want := sms.Inbound{ID: "u1", From: "+15551234567", To: "+12125551234", Text: "Hello, wörld!"}

	var multipartBody bytes.Buffer
	mw := multipart.NewWriter(&multipartBody)
	for k, v := range map[string]string{"SMS_UUID": "u1", "SMS_SRC_ADDR": want.From, "SMS_DST_ADDR": want.To, "SMS_TEXT": want.Text} {
		require.NoError(t, mw.WriteField(k, v))
	}
	require.NoError(t, mw.Close())

	form := url.Values{"SMS_UUID": {"u1"}, "SMS_SRC_ADDR": {want.From}, "SMS_DST_ADDR": {want.To}, "SMS_TEXT": {want.Text}}
	query := "/webhook/sms?" + form.Encode()

	cases := []struct {
		name        string
		path        string
		contentType string
		body        string
	}{
		{
			"json", "/webhook/sms", "application/json",
			`{"SMS_UUID":"u1","SMS_SRC_ADDR":"+15551234567","SMS_DST_ADDR":"+12125551234","SMS_TEXT":"Hello, wörld!","SMS_TIME":"Wed, 21 Oct 2015 07:28:00 GMT"}`,
		},
		{
			"json base64 text", "/webhook/sms", "application/json",
			`{"SMS_UUID":"u1","SMS_SRC_ADDR":"+15551234567","SMS_DST_ADDR":"+12125551234","SMS_TEXT_BASE64_ENCODED":"` + base64.StdEncoding.EncodeToString([]byte(want.Text)) + `"}`,
		},
		{
			"lowercase keys", "/webhook/sms", "application/json",
			`{"sms_uuid":"u1","sms_src_addr":"+15551234567","sms_dst_addr":"+12125551234","sms_text":"Hello, wörld!"}`,
		},
		{"url encoded", "/webhook/sms", "application/x-www-form-urlencoded", form.Encode()},
		{"multipart", "/webhook/sms", mw.FormDataContentType(), multipartBody.String()},
		{"query parameters", query, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			resp := e.do(webhook(http.MethodPost, tc.path, tc.contentType, []byte(tc.body)))
			require.Equal(t, http.StatusNoContent, resp.Code, resp.Body.String())
			require.Len(t, e.sms.got, 1)
			assert.Equal(t, want, e.sms.got[0])
		})
	}
}

func TestSMSWebhookResponses(t *testing.T) {
	body := []byte(`{"SMS_SRC_ADDR":"1555","SMS_DST_ADDR":"12125551234","SMS_TEXT":"x"}`)
	for name, tc := range map[string]struct {
		err  error
		code int
	}{
		"accepted":         {nil, http.StatusNoContent},
		"unmapped number":  {sms.ErrNoRoute, http.StatusNoContent},
		"invalid number":   {sms.ErrInvalid, http.StatusBadRequest},
		"failure to retry": {errors.New("db down"), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.sms.err = tc.err
			assert.Equal(t, tc.code, e.do(webhook(http.MethodPost, "/webhook/sms", "application/json", body)).Code)
		})
	}

	t.Run("missing fields", func(t *testing.T) {
		e := newEnv(t)
		resp := e.do(webhook(http.MethodPost, "/webhook/sms", "application/json", []byte(`{"SMS_TEXT":"x"}`)))
		assert.Equal(t, http.StatusBadRequest, resp.Code)
		assert.Empty(t, e.sms.got)
	})

	t.Run("GET is not accepted", func(t *testing.T) {
		e := newEnv(t)
		resp := e.do(webhook(http.MethodGet, "/webhook/sms?SMS_SRC_ADDR=1&SMS_DST_ADDR=2&SMS_TEXT=x", "", nil))
		assert.GreaterOrEqual(t, resp.Code, 400)
		assert.Empty(t, e.sms.got)
	})
}

func gzipped(t *testing.T, s string) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	_, err := gz.Write([]byte(s))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	return b.Bytes()
}

func TestCallEventsWebhook(t *testing.T) {
	start := `{"type":"incoming-call-start-event","id":"10-AB","attributes":{"time_start":"2020-03-05T11:05:33.879559+00:00","did_number":"123456789123","src_number":"111111222222"}}`

	t.Run("plain", func(t *testing.T) {
		e := newEnv(t)
		resp := e.do(webhook(http.MethodPost, "/webhook/call-events", "application/vnd.api+json", []byte(start)))
		require.Equal(t, http.StatusNoContent, resp.Code)
		require.Len(t, e.calls.got, 1)
		assert.Equal(t, calls.TypeStart, e.calls.got[0].Type)
		assert.Equal(t, "123456789123", e.calls.got[0].Attributes.DIDNumber)
	})

	t.Run("gzip CDR batch", func(t *testing.T) {
		e := newEnv(t)
		batch := `{"type":"inbound-cdr","id":"a","attributes":{"did_number":"1","is_last_cdr":true,"time_connect":null}}
{"type":"inbound-cdr","id":"b","attributes":{"did_number":"2","is_last_cdr":true,"time_connect":"2025-02-14T14:36:58"}}
`
		r := webhook(http.MethodPost, "/webhook/cdr", "text/plain", gzipped(t, batch))
		r.Header.Set("Content-Encoding", "gzip")
		resp := e.do(r)
		require.Equal(t, http.StatusNoContent, resp.Code, resp.Body.String())
		require.Len(t, e.calls.got, 2)
		assert.Nil(t, e.calls.got[0].Attributes.TimeConnect)
		require.NotNil(t, e.calls.got[1].Attributes.TimeConnect)
	})

	t.Run("malformed", func(t *testing.T) {
		e := newEnv(t)
		for _, body := range []string{"", "not json", `{"type":`} {
			assert.Equal(t, http.StatusBadRequest, e.do(webhook(http.MethodPost, "/webhook/call-events", "application/json", []byte(body))).Code, body)
		}
		r := webhook(http.MethodPost, "/webhook/cdr", "text/plain", []byte("not gzip"))
		r.Header.Set("Content-Encoding", "gzip")
		assert.Equal(t, http.StatusBadRequest, e.do(r).Code)
	})

	t.Run("processing failure asks DIDWW to retry", func(t *testing.T) {
		e := newEnv(t)
		e.calls.err = errors.New("db down")
		assert.Equal(t, http.StatusInternalServerError, e.do(webhook(http.MethodPost, "/webhook/call-events", "application/json", []byte(start))).Code)
	})
}

func TestBuyAction(t *testing.T) {
	postID, channelID := model.NewId(), model.NewId()
	body, err := json.Marshal(model.PostActionIntegrationRequest{
		UserId:    "spoofed",
		PostId:    postID,
		ChannelId: channelID,
		Context:   map[string]any{"token": "tok", "action": "confirm"},
	})
	require.NoError(t, err)

	t.Run("requires a session", func(t *testing.T) {
		e := newEnv(t)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/actions/buy", bytes.NewReader(body))
		assert.Equal(t, http.StatusUnauthorized, e.do(r).Code)
		assert.Empty(t, e.buys.userID)
	})

	t.Run("acts as the session user", func(t *testing.T) {
		e := newEnv(t)
		// The confirmation is ephemeral, so it's replaced in place for the session user.
		e.api.On("UpdateEphemeralPost", "realuser", mock.MatchedBy(func(p *model.Post) bool {
			return p.Id == postID && p.ChannelId == channelID && p.Message == "done"
		})).Return(&model.Post{}).Once()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/actions/buy", bytes.NewReader(body))
		r.Header.Set("Mattermost-User-ID", "realuser")
		resp := e.do(r)
		require.Equal(t, http.StatusOK, resp.Code)
		assert.Equal(t, "realuser", e.buys.userID)
		assert.Equal(t, "tok", e.buys.token)
		assert.Equal(t, "confirm", e.buys.action)

		var out model.PostActionIntegrationResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		assert.Nil(t, out.Update, "the server can't update an ephemeral post")
		assert.Empty(t, out.EphemeralText)
	})
}

func TestBodyLimit(t *testing.T) {
	e := newEnv(t)
	big := `{"SMS_SRC_ADDR":"1","SMS_DST_ADDR":"2","SMS_TEXT":"` + strings.Repeat("a", maxWebhookBodyBytes) + `"}`
	resp := e.do(webhook(http.MethodPost, "/webhook/sms", "application/json", []byte(big)))
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.Code)
}
