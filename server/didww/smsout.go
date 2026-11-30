package didww

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pkg/errors"
)

const (
	smsOutPath        = "/outbound_messages"
	smsOutTimeout     = 15 * time.Second
	smsOutMaxAttempts = 3
	// MaxSMSLength caps outbound text. DIDWW splits long messages into segments; 1600
	// characters (10 concatenated GSM segments) keeps cost predictable.
	MaxSMSLength = 1600
)

// ErrRejected wraps a 4xx answer from SMS OUT that retrying won't fix.
var ErrRejected = errors.New("rejected by DIDWW")

// ErrInvalidEndpoint wraps the reason the SMS OUT endpoint setting was refused.
var ErrInvalidEndpoint = errors.New("invalid SMS OUT endpoint")

// ErrUnconfirmed wraps a failure after the request may have reached DIDWW (a timeout, a
// dropped connection or a 5xx answer): the SMS may or may not have been sent. These are
// never retried, because DIDWW has no idempotency key and a retry could send it twice.
var ErrUnconfirmed = errors.New("SMS delivery to DIDWW unconfirmed")

type smsOut struct {
	endpoint   string
	username   string
	password   string
	httpClient *http.Client
	backoff    func(attempt int) time.Duration
}

// NewSMSSender returns an SMSSender for a DIDWW SMS HTTP OUT trunk. Unless allowInsecure is
// set (Mattermost developer mode, for local testing), endpoint must be https on a DIDWW
// sms-out host, so a mistyped setting can't make the plugin post credentials elsewhere.
func NewSMSSender(endpoint, username, password string, allowInsecure bool) (SMSSender, error) {
	if endpoint == "" || username == "" || password == "" {
		return nil, ErrNotConfigured
	}
	if err := ValidateSMSOutEndpoint(endpoint, allowInsecure); err != nil {
		return nil, err
	}
	return &smsOut{
		endpoint:   strings.TrimRight(endpoint, "/"),
		username:   username,
		password:   password,
		httpClient: &http.Client{Timeout: smsOutTimeout},
		backoff:    func(attempt int) time.Duration { return time.Duration(attempt) * time.Second },
	}, nil
}

// ValidateSMSOutEndpoint checks the SMS OUT endpoint setting.
func ValidateSMSOutEndpoint(endpoint string, allowInsecure bool) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: it must be an absolute URL", ErrInvalidEndpoint)
	}
	if allowInsecure {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" || (host != "sms-out.didww.com" && !strings.HasSuffix(host, ".sms-out.didww.com")) {
		return fmt.Errorf("%w: it must be https://sms-out.didww.com or a regional https://*.sms-out.didww.com endpoint", ErrInvalidEndpoint)
	}
	return nil
}

type outboundMessage struct {
	Data struct {
		Type       string `json:"type"`
		Attributes struct {
			Destination string `json:"destination"`
			Source      string `json:"source"`
			Content     string `json:"content"`
		} `json:"attributes"`
	} `json:"data"`
}

func (s *smsOut) Send(ctx context.Context, from, to, text string) error {
	var msg outboundMessage
	msg.Data.Type = "outbound_messages"
	msg.Data.Attributes.Source = NormalizeNumber(from)
	msg.Data.Attributes.Destination = NormalizeNumber(to)
	msg.Data.Attributes.Content = text
	body, err := json.Marshal(msg)
	if err != nil {
		return errors.Wrap(err, "failed to encode message")
	}

	var lastErr error
	for attempt := 1; attempt <= smsOutMaxAttempts; attempt++ {
		retry, err := s.post(ctx, body)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retry || attempt == smsOutMaxAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.backoff(attempt)):
		}
	}
	return lastErr
}

// post sends one request and reports whether a failure is safe to retry: only a 429 or a
// connection that was never established, so DIDWW can't have accepted the message.
func (s *smsOut) post(ctx context.Context, body []byte) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint+smsOutPath, bytes.NewReader(body))
	if err != nil {
		return false, errors.Wrap(err, "failed to build request")
	}
	req.SetBasicAuth(s.username, s.password)
	req.Header.Set("Content-Type", "application/vnd.api+json")
	req.Header.Set("Accept", "application/vnd.api+json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if ctx.Err() == nil && isDialError(err) {
			return true, errors.Wrap(err, "SMS OUT connection failed")
		}
		return false, fmt.Errorf("%w: %w", ErrUnconfirmed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return true, fmt.Errorf("SMS OUT returned %d", resp.StatusCode)
	case resp.StatusCode >= 500:
		return false, fmt.Errorf("%w: status %d", ErrUnconfirmed, resp.StatusCode)
	default:
		return false, fmt.Errorf("%w: status %d: %s", ErrRejected, resp.StatusCode, strings.TrimSpace(string(detail)))
	}
}

// isDialError reports whether err happened while connecting (DNS lookup, TCP connect),
// before any of the request was written.
func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}
