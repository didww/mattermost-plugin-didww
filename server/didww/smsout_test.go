package didww

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeNumber(t *testing.T) {
	assert.Equal(t, "12125551234", NormalizeNumber("+1 (212) 555-1234"))
	assert.Equal(t, "", NormalizeNumber("anonymous"))
	assert.True(t, IsValidNumber("12125551234"))
	assert.False(t, IsValidNumber("123"))
	assert.False(t, IsValidNumber("+12125551234"))
	assert.Equal(t, "+12125551234", FormatNumber("12125551234"))
}

func TestNormalizeSender(t *testing.T) {
	for raw, want := range map[string]string{
		"+1 (555) 123-4567": "15551234567",
		"Google":            "Google",
		" AMZN2 ":           "AMZN2",
		"My-Bank & Co":      "My-Bank & Co",
		"@channel **x**":    "channel x",
		"[a](http://b.c)":   "ahttpbc",
		"***":               "",
	} {
		assert.Equal(t, want, NormalizeSender(raw), raw)
	}
	assert.True(t, IsSenderID("Google"))
	assert.False(t, IsSenderID("15551234567"))
	assert.False(t, IsSenderID(""))
	assert.Equal(t, "Google", FormatNumber("Google"))
}

func TestValidateSMSOutEndpoint(t *testing.T) {
	for endpoint, ok := range map[string]bool{
		"https://sms-out.didww.com":          true,
		"https://eu.sms-out.didww.com/":      true,
		"https://nyc.us.sms-out.didww.com":   true,
		"http://sms-out.didww.com":           false,
		"https://sms-out.didww.com.evil.com": false,
		"https://evil.com":                   false,
		"not a url":                          false,
	} {
		err := ValidateSMSOutEndpoint(endpoint, false)
		assert.Equal(t, ok, err == nil, endpoint)
		if !ok {
			assert.ErrorIs(t, err, ErrInvalidEndpoint, endpoint)
		}
	}
	_, err := NewSMSSender("https://evil.com", "user", "pass", false)
	assert.ErrorIs(t, err, ErrInvalidEndpoint)
	assert.NoError(t, ValidateSMSOutEndpoint("http://localhost:9999", true))
}

func newTestSender(t *testing.T, handler http.HandlerFunc) *smsOut {
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	sender, err := NewSMSSender(srv.URL, "user", "pass", true)
	require.NoError(t, err)
	s := sender.(*smsOut)
	s.backoff = func(int) time.Duration { return time.Millisecond }
	return s
}

func TestSMSOutSend(t *testing.T) {
	t.Run("sends a JSON:API message with basic auth", func(t *testing.T) {
		var got outboundMessage
		s := newTestSender(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/outbound_messages", r.URL.Path)
			assert.Equal(t, "application/vnd.api+json", r.Header.Get("Content-Type"))
			user, pass, ok := r.BasicAuth()
			assert.True(t, ok)
			assert.Equal(t, "user", user)
			assert.Equal(t, "pass", pass)
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
			w.WriteHeader(http.StatusAccepted)
		})

		require.NoError(t, s.Send(context.Background(), "+1 212 555 1234", "+15551234567", "Hello"))
		assert.Equal(t, "outbound_messages", got.Data.Type)
		assert.Equal(t, "12125551234", got.Data.Attributes.Source)
		assert.Equal(t, "15551234567", got.Data.Attributes.Destination)
		assert.Equal(t, "Hello", got.Data.Attributes.Content)
	})

	t.Run("retries rate limits", func(t *testing.T) {
		var calls atomic.Int32
		s := newTestSender(t, func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) < 3 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		require.NoError(t, s.Send(context.Background(), "12125551234", "15551234567", "Hi"))
		assert.EqualValues(t, 3, calls.Load())
	})

	t.Run("does not retry rejections", func(t *testing.T) {
		var calls atomic.Int32
		s := newTestSender(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			http.Error(w, `{"errors":[{"detail":"invalid source"}]}`, http.StatusUnprocessableEntity)
		})
		err := s.Send(context.Background(), "12125551234", "15551234567", "Hi")
		require.ErrorIs(t, err, ErrRejected)
		assert.EqualValues(t, 1, calls.Load())
	})

	t.Run("does not retry server errors, which may have sent the SMS", func(t *testing.T) {
		var calls atomic.Int32
		s := newTestSender(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		})
		err := s.Send(context.Background(), "12125551234", "15551234567", "Hi")
		require.ErrorIs(t, err, ErrUnconfirmed)
		assert.EqualValues(t, 1, calls.Load())
	})

	t.Run("does not retry timeouts", func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		s := newTestSender(t, func(_ http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			<-release
		})
		t.Cleanup(func() { close(release) })
		s.httpClient.Timeout = 50 * time.Millisecond
		err := s.Send(context.Background(), "12125551234", "15551234567", "Hi")
		require.ErrorIs(t, err, ErrUnconfirmed)
		assert.EqualValues(t, 1, calls.Load())
	})

	t.Run("retries when the connection can't be made", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()
		require.NoError(t, ln.Close())

		sender, err := NewSMSSender("http://"+addr, "user", "pass", true)
		require.NoError(t, err)
		s := sender.(*smsOut)
		var attempts atomic.Int32
		s.backoff = func(int) time.Duration { attempts.Add(1); return time.Millisecond }

		err = s.Send(context.Background(), "12125551234", "15551234567", "Hi")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrUnconfirmed)
		assert.EqualValues(t, smsOutMaxAttempts-1, attempts.Load())
	})

	t.Run("requires credentials", func(t *testing.T) {
		_, err := NewSMSSender("https://sms-out.didww.com", "", "", false)
		assert.ErrorIs(t, err, ErrNotConfigured)
	})
}
