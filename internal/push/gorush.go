// Package push sends alarm, alert, and Live Activity notifications to
// devices through gorush, the sidecar's push gateway (spec §5.4/§6). It also
// defines the terminal-failure classification (§6.5) the feedback webhook
// uses to prune dead tokens.
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/OneBusAway/sidecar/internal/httpx"
)

// gorushTimeout bounds one Send call. Without it, a gorush connection that
// hangs (rather than erroring) never returns, and the alarm scheduler's
// errgroup -- which caps concurrent sends -- eventually has every slot
// stuck on a dead send and stalls firing for every rider, permanently.
const gorushTimeout = 10 * time.Second

// gorushNotification is the subset of gorush's request schema this sidecar
// uses (POST /api/push). Priority is always "high": alarm pushes are
// time-sensitive by definition, and gorush maps it to APNs priority 10 /
// FCM high so an idle phone does not hold the wake-the-rider push.
type gorushNotification struct {
	Tokens      []string `json:"tokens"`
	Platform    int      `json:"platform"`
	Title       string   `json:"title,omitempty"`
	Message     string   `json:"message"`
	Priority    string   `json:"priority"`
	Development bool     `json:"development,omitempty"`
	// Topic is the APNs topic (the app's bundle id). Required by Apple under
	// token-based (.p8) auth -- without it every push bounces MissingTopic --
	// and gorush has no global setting for it, so it rides on each request.
	Topic string         `json:"topic,omitempty"`
	Data  map[string]any `json:"data,omitempty"`
	// NotifID is echoed back by gorush in its response logs and in feedback
	// webhook payloads, which is the only way a failure reported for a
	// batched push finds its way back to the push that sent it.
	NotifID string `json:"notif_id,omitempty"`
}

// Gorush is a Sender backed by one gorush instance's HTTP push API.
type Gorush struct {
	pushURL   string
	apnsTopic string
	http      *http.Client

	logger       *slog.Logger // SetLogger; nil means slog.Default()
	maskedWarned atomic.Bool  // MaskedTokenWarning logged once
}

// NewGorush builds a Gorush that posts to baseURL's /api/push (a bare
// host:port is treated as http://) and stamps
// apnsTopic (the iOS app's bundle id) onto every iOS notification; an empty
// topic is sent as no field, which APNs rejects under .p8 auth, so callers
// should treat empty as misconfiguration (main warns at boot). A nil
// httpClient defaults to http.DefaultClient. If the given client has no
// Timeout set, NewGorush uses a copy with a 10-second Timeout rather than
// the caller's client as-is -- see gorushTimeout -- following
// httpx.NoRedirectClient's copy-don't-mutate rule so a shared
// http.DefaultClient is never altered out from under other callers.
func NewGorush(baseURL, apnsTopic string, httpClient *http.Client) *Gorush {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	client := httpx.NoRedirectClient(httpClient)
	if client.Timeout == 0 {
		client.Timeout = gorushTimeout
	}
	// A scheme-less address is taken as plain HTTP: Render's Blueprint
	// fromService "hostport" hands out "name-xxxx:8088", and the private
	// network it names is unencrypted.
	if !strings.Contains(baseURL, "://") {
		baseURL = "http://" + baseURL
	}
	return &Gorush{
		pushURL:   strings.TrimRight(baseURL, "/") + "/api/push",
		apnsTopic: apnsTopic,
		http:      client,
	}
}

// Send posts n to gorush as a single-notification batch and reports a
// response that refuses it or a transport failure as an error. A nil return means
// gorush accepted the notification, not that the device received it --
// delivery failures come back asynchronously via the feedback webhook
// (§6.5).
func (g *Gorush) Send(ctx context.Context, n Notification) error {
	resp, err := g.sendNotification(ctx, n, n.NotifID)
	if err != nil {
		return err
	}
	return resp.acceptanceError()
}

// gorushResponse is the subset of gorush's /api/push response this sidecar
// reads. Logs is populated only in core.sync mode, and may carry
// succeeded-push entries as well as failed-push ones.
type gorushResponse struct {
	Counts *int64 `json:"counts"`
	Logs   []struct {
		Type  string `json:"type"`
		Token string `json:"token"`
		Error string `json:"error"`
	} `json:"logs"`
}

var errGorushNoTargets = errors.New("push: gorush did not accept any notification targets")

// acceptanceError detects an explicit refusal of the entire notification.
// Gorush omits disabled platforms before counting targets and returns HTTP
// 200 with counts: 0 and empty logs. A gateway that omits counts still uses
// the HTTP status as its acknowledgement.
func (r gorushResponse) acceptanceError() error {
	if r.Counts != nil && *r.Counts == 0 {
		return errGorushNoTargets
	}
	return nil
}

// gorushFailedPush is the log entry type gorush uses for a rejected token.
const gorushFailedPush = "failed-push"

// SendBatch posts n to gorush with notifID stamped on the request and
// returns every inline rejection from the response logs (design spec §2.5).
// If gorush explicitly refused the entire notification, mark each token as
// rejected so the dispatcher can still send other platform groups in the page.
func (g *Gorush) SendBatch(ctx context.Context, n Notification, notifID string) (BatchResult, error) {
	resp, err := g.sendNotification(ctx, n, notifID)
	if err != nil {
		return BatchResult{}, err
	}
	var res BatchResult
	if refusal := resp.acceptanceError(); refusal != nil {
		for _, token := range n.Tokens {
			res.Rejected = append(res.Rejected, Rejection{Token: token, Reason: refusal.Error()})
		}
		return res, nil
	}
	for _, l := range resp.Logs {
		if l.Type != gorushFailedPush || l.Token == "" {
			continue
		}
		if IsMaskedToken(l.Token) {
			g.warnMasked()
		}
		res.Rejected = append(res.Rejected, Rejection{Token: l.Token, Reason: l.Error})
	}
	return res, nil
}

func (g *Gorush) sendNotification(ctx context.Context, n Notification, notifID string) (gorushResponse, error) {
	if notifID == "" {
		notifID = n.NotifID
	}
	gn := gorushNotification{
		Tokens:   n.Tokens,
		Platform: int(n.Platform),
		Title:    n.Title,
		Message:  n.Message,
		Priority: "high",
		Data:     n.Data,
		NotifID:  notifID,
	}
	if n.Platform == PlatformIOS {
		gn.Development = n.Sandbox
		gn.Topic = g.apnsTopic
	}
	return g.post(ctx, map[string]any{"notifications": []gorushNotification{gn}})
}

// gorushMaxResponse caps how much of a gorush response body is read. In
// sync mode the logs grow with the batch; a bounded read keeps a runaway
// or hostile body from being buffered whole.
const gorushMaxResponse = 1 << 20

// post submits one /api/push batch and reads its bounded acknowledgement
// and any sync-mode logs. Never include the response body in
// an error: gorush error bodies echo the notification, tokens included.
func (g *Gorush) post(ctx context.Context, batch any) (gorushResponse, error) {
	body, err := json.Marshal(batch)
	if err != nil {
		return gorushResponse{}, fmt.Errorf("push: marshal notification: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.pushURL, bytes.NewReader(body))
	if err != nil {
		return gorushResponse{}, fmt.Errorf("push: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.http.Do(req)
	if err != nil {
		return gorushResponse{}, &transportError{err: err}
	}
	defer resp.Body.Close()
	// Read the body so the connection is reused. A read or decode failure
	// means there is no reliable acknowledgement beyond the HTTP status.
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, gorushMaxResponse)) //nolint:errcheck // a truncated body only costs rejection detail
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return gorushResponse{}, fmt.Errorf("push: gorush returned status %d", resp.StatusCode)
	}
	var result gorushResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return gorushResponse{}, nil
	}
	return result, nil
}

// liveActivityTopicSuffix is appended to the app bundle id to form the APNs
// topic for Live Activity pushes (spec §6.6). gorush does not derive it.
const liveActivityTopicSuffix = ".push-type.liveactivity"

// gorushLiveActivity is gorush's Live Activity request shape. The date keys
// and content-state are HYPHENATED because they map 1:1 onto APNs aps keys;
// gorush's unmarshaller silently drops snake_case variants and the activity
// then never updates. No title/message: a Live Activity push has no alert.
type gorushLiveActivity struct {
	Tokens        []string `json:"tokens"`
	Platform      int      `json:"platform"`
	PushType      string   `json:"push_type"`
	Priority      string   `json:"priority"`
	Topic         string   `json:"topic"`
	Development   bool     `json:"development,omitempty"`
	Event         string   `json:"event"`
	ContentState  any      `json:"content-state"`
	Timestamp     int64    `json:"timestamp"`
	StaleDate     int64    `json:"stale-date,omitempty"`
	DismissalDate int64    `json:"dismissal-date,omitempty"`
	NotifID       string   `json:"notif_id,omitempty"`
}

// SendLiveActivity posts p as a liveactivity push at APNs priority 10
// (gorush "high"); at priority 5 an idle phone holds every push and the
// Lock Screen freezes (spec §6.6). An empty APNs topic is refused without a
// request: unlike Send, where gorush's own config might supply a topic, a
// bare ".push-type.liveactivity" would bounce BadTopic every minute for
// eight hours (design spec §2.7).
func (g *Gorush) SendLiveActivity(ctx context.Context, p LiveActivityPush) error {
	if g.apnsTopic == "" {
		return errors.New("push: live activity push requires an APNs topic (--apns-topic)")
	}
	if p.Timestamp.IsZero() {
		return errors.New("push: live activity push requires a timestamp")
	}
	n := gorushLiveActivity{
		Tokens:       []string{p.Token},
		Platform:     int(PlatformIOS),
		PushType:     "liveactivity",
		Priority:     "high",
		Topic:        g.apnsTopic + liveActivityTopicSuffix,
		Development:  p.Sandbox,
		Event:        p.Event,
		ContentState: p.ContentState,
		Timestamp:    p.Timestamp.Unix(),
		NotifID:      p.NotifID,
	}
	if !p.StaleDate.IsZero() {
		n.StaleDate = p.StaleDate.Unix()
	}
	if !p.DismissalDate.IsZero() {
		n.DismissalDate = p.DismissalDate.Unix()
	}
	resp, err := g.post(ctx, map[string]any{"notifications": []gorushLiveActivity{n}})
	if err != nil {
		return err
	}
	if acceptanceErr := resp.acceptanceError(); acceptanceErr != nil {
		return acceptanceErr
	}
	// A synchronous response can retain failed attempts from APNs retries
	// that later succeeded. A terminal token rejection is never retried.
	// The response belongs to our single target even when its token is masked.
	for _, log := range resp.Logs {
		if log.Type == gorushFailedPush && IsTerminal(log.Error) {
			return ErrLiveActivityTokenRejected
		}
	}
	return nil
}

// transportError is a failed request to gorush with the gateway's address
// kept out of its text (SC-18). net/http's *url.Error prints the full URL,
// and the *net.OpError inside it prints the dialled host:port; the alert
// push dispatcher stores this text as last_error and the admin API returns
// it to every region key holder, so neither may reach Error(). The cause is
// still reachable through Unwrap, so errors.Is(err, context.DeadlineExceeded)
// and friends behave exactly as before.
type transportError struct{ err error }

func (e *transportError) Error() string {
	return "push: gorush request failed: " + describeTransportFailure(e.err)
}

func (e *transportError) Unwrap() error { return e.err }

// wsaECONNREFUSED is Winsock's WSAECONNREFUSED, errno 10061: the
// connection-refused error a failed dial returns on Windows. On Windows
// syscall.ECONNREFUSED is an invented placeholder (APPLICATION_ERROR + N)
// that a real Winsock error never equals, and Go's syscall package defines
// no name for 10061, so errors.Is(err, syscall.ECONNREFUSED) alone never
// matches a Windows connection refusal. No other platform produces errno
// 10061, so matching it is harmless elsewhere.
const wsaECONNREFUSED = syscall.Errno(10061)

// isConnectionRefused reports whether err wraps a connection-refused error,
// on any platform: syscall.ECONNREFUSED, or Winsock WSAECONNREFUSED (10061)
// on Windows.
func isConnectionRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, wsaECONNREFUSED)
}

// wsaECONNRESET is Winsock's WSAECONNRESET, errno 10054.
const wsaECONNRESET = syscall.Errno(10054)

// isConnectionReset reports whether err wraps a connection reset, including
// Winsock WSAECONNRESET (10054) on Windows.
func isConnectionReset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, wsaECONNRESET)
}

// describeTransportFailure names the class of a transport failure in words
// that carry no address.
func describeTransportFailure(err error) string {
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timed out"
	case isConnectionRefused(err):
		return "connection refused"
	case isConnectionReset(err):
		return "connection reset"
	case errors.As(err, &dnsErr):
		return "host lookup failed"
	default:
		return "transport error"
	}
}
