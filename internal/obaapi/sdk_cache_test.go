package obaapi

import (
	"errors"
	"log/slog"
	"testing"
)

func TestSDKCacheReleasesOldRegionConfiguration(t *testing.T) {
	t.Parallel()

	client := newClient("", nil, slog.New(slog.DiscardHandler), MaxResponseBytes)
	tampa := testRegion("https://original.example", "first-key")
	tampa.ID = 0
	puget := testRegion("https://puget.example", "independent-key")
	pugetClient, err := client.sdkFor(puget)
	if err != nil {
		t.Fatalf("register Puget Sound client: %v", err)
	}
	old, err := client.sdkFor(tampa)
	if err != nil {
		t.Fatalf("register Tampa Bay client: %v", err)
	}
	tampa.OBAAPIKey = "second-key"
	rotated, err := client.sdkFor(tampa)
	if err != nil || rotated == old {
		t.Fatalf("rotated client = %p, error %v; want a replacement for %p", rotated, err, old)
	}
	tampa.OBABaseURL = "https://replacement.example"
	moved, err := client.sdkFor(tampa)
	if err != nil || moved == rotated {
		t.Fatalf("moved client = %p, error %v; want a replacement for %p", moved, err, rotated)
	}
	if got := len(client.sdks); got != 2 {
		t.Errorf("cached clients after two configuration changes = %d, want one per region", got)
	}
	if same, sameErr := client.sdkFor(puget); sameErr != nil || pugetClient != same {
		t.Errorf("the other region's client changed: %p, %v", same, sameErr)
	}

	tampa.OBAAPIKey = ""
	if _, keyErr := client.sdkFor(tampa); !errors.Is(keyErr, ErrNotConfigured) {
		t.Fatalf("cleared region key: %v, want ErrNotConfigured", keyErr)
	}
	if got := len(client.sdks); got != 1 {
		t.Errorf("cached clients after clearing one region = %d, want only Puget Sound", got)
	}
}
