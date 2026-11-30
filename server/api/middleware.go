package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/pluginapi/experimental/bot/logger"
)

type pluginContextKey struct{}

type loggerContextKey struct{}

// requestLogger returns the logger attached by logRequests, which tags every line with the requesting user.
func requestLogger(r *http.Request) logger.Logger {
	return r.Context().Value(loggerContextKey{}).(logger.Logger)
}

// pluginContext returns the session details ServeHTTP received, for audit records.
func pluginContext(r *http.Request) *plugin.Context {
	c, _ := r.Context().Value(pluginContextKey{}).(*plugin.Context)
	return c
}

// logRequests attaches a request-scoped logger and logs every request at debug level,
// since the server doesn't log plugin requests.
func (h *Handler) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		log := logger.New(h.pluginAPI).With(logger.LogContext{
			"user_id": r.Header.Get("Mattermost-User-ID"),
		})
		r = r.WithContext(context.WithValue(r.Context(), loggerContextKey{}, log))
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		// The query string is omitted because it may carry tokens or other secrets.
		log.With(logger.LogContext{
			"method":   r.Method,
			"path":     r.URL.Path,
			"status":   rec.status,
			"duration": time.Since(start).String(),
		}).Debugf("HTTP request")
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

// WriteHeader records only the first status, since later ones never reach the client.
func (r *statusRecorder) WriteHeader(status int) {
	if !r.wroteHeader {
		r.status = status
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wroteHeader = true
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// recoverPanic stops a panicking handler from crashing the plugin process.
// The server deactivates a plugin that crashes repeatedly.
func (h *Handler) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if panicVal := recover(); panicVal != nil {
				requestLogger(r).With(logger.LogContext{
					"path":  r.URL.Path,
					"panic": fmt.Sprint(panicVal),
					"stack": string(debug.Stack()),
				}).Errorf("Recovered from panic in HTTP handler")
				// Once the response has started, an error body would be appended to it.
				if !rec.wroteHeader {
					http.Error(w, "Internal server error", http.StatusInternalServerError)
				}
			}
		}()

		next.ServeHTTP(rec, r)
	})
}

// limitRequestBody bounds how much of a request body a handler will read.
func limitRequestBody(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

func setSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// MattermostAuthorizationRequired can trust Mattermost-User-ID because the server sets it only after authenticating the request.
func (h *Handler) MattermostAuthorizationRequired(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mattermost-User-ID") == "" {
			http.Error(w, "Not authorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// webhookAuthHeader carries the secret generated in the plugin settings. DIDWW SMS trunks and
// Call Events both support custom headers; a header stays out of proxy and access logs, unlike
// a query parameter.
const webhookAuthHeader = "X-Webhook-Secret"

// webhookSecretRequired rejects webhook calls without the configured secret, and all of them
// while the secret is unset.
func (h *Handler) webhookSecretRequired(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret := h.webhookSecret()
		provided := r.Header.Get(webhookAuthHeader)
		// ConstantTimeCompare keeps response timing from revealing how much of the secret matched.
		if secret == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(secret)) != 1 {
			h.warnRejectedWebhook(r, secret == "")
			writeError(w, r, http.StatusUnauthorized, "Invalid webhook secret", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authWarnInterval spaces out the warnings about rejected webhook calls. Anyone can reach the
// webhook routes, and a warning per call would let them flood the log.
const authWarnInterval = time.Minute

// warnRejectedWebhook logs why DIDWW's deliveries aren't arriving, which is otherwise
// invisible to an admin who mistyped the secret in DIDWW or never generated one.
func (h *Handler) warnRejectedWebhook(r *http.Request, secretUnset bool) {
	now := time.Now().UnixNano()
	last := h.lastAuthWarn.Load()
	if (last != 0 && now-last < int64(authWarnInterval)) || !h.lastAuthWarn.CompareAndSwap(last, now) {
		return
	}
	message := "Rejected a webhook call with a missing or wrong " + webhookAuthHeader + " header. It must carry the webhook secret from the DIDWW plugin settings."
	if secretUnset {
		message = "Rejected a webhook call because the webhook secret isn't set. Generate it in the DIDWW plugin settings and send it in the " + webhookAuthHeader + " header."
	}
	requestLogger(r).With(logger.LogContext{"path": r.URL.Path}).Warnf("%s Further rejections aren't logged for a minute.", message)
}

type errorResponse struct {
	Error string `json:"error"`
}

// writeError sends a message that is safe to show users and logs err, which may hold
// internal details such as SQL errors or upstream responses, only on the server.
func writeError(w http.ResponseWriter, r *http.Request, status int, message string, err error) {
	if err != nil {
		requestLogger(r).WithError(err).Errorf("%s", message)
	}
	writeJSON(w, r, status, errorResponse{Error: message})
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		requestLogger(r).WithError(err).Warnf("Failed to write response")
	}
}
