package push

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type gorushAcceptanceResponse string

func (response gorushAcceptanceResponse) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(string(response))),
	}, nil
}

func TestGorushZeroCountRejectsDisabledPlatform(t *testing.T) {
	t.Parallel()
	const rejected = gorushAcceptanceResponse(`{"success":"ok","counts":0,"logs":[]}`)
	g := NewGorush("http://gorush.example", "org.onebusaway", &http.Client{Transport: rejected})
	ctx := context.Background()
	n := Notification{Tokens: []string{"device-a", "device-b"}, Platform: PlatformAndroid}

	res, err := g.SendBatch(ctx, n, "notification-id")
	if err != nil {
		t.Fatalf("SendBatch: %v", err)
	}
	if len(res.Rejected) != len(n.Tokens) {
		t.Fatalf("SendBatch rejected %d tokens, want %d", len(res.Rejected), len(n.Tokens))
	}
	for i, rejection := range res.Rejected {
		if rejection.Token != n.Tokens[i] || rejection.Reason == "" {
			t.Errorf("rejection %d = %+v, want reason for %s", i, rejection, n.Tokens[i])
		}
	}
	if err := g.Send(ctx, n); err == nil {
		t.Error("Send succeeded even though gorush did not accept the notification")
	}
	if err := g.SendLiveActivity(ctx, LiveActivityPush{
		Token: "activity-device", Event: "update", Timestamp: time.Unix(1800000000, 0),
	}); err == nil {
		t.Error("SendLiveActivity succeeded even though gorush did not accept the update")
	}
}
