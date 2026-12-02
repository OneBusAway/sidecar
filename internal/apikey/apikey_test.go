package apikey_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/apikey"
)

// TestLogValueOmitsHashes is the leak test. A hash is not a live credential,
// but it IS the lookup key: an attacker holding a database backup plus a hash
// from a log line learns nothing new, while an attacker holding only the log
// learns which row to target. regions.Region.LogValue omits the OBA key for
// the same reason; these two types follow it.
func TestLogValueOmitsHashes(t *testing.T) {
	t.Parallel()

	const hash = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00"
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Info("region key",
		"key", apikey.RegionKey{
			ID: 3, RegionID: 1, Name: "obacloud", KeyHash: hash,
			CreatedBy: apikey.Actor{Kind: apikey.ActorPrincipal, ID: 2}, CreatedAt: at,
		})
	logger.Info("principal",
		"principal", apikey.ServicePrincipal{ID: 2, Name: "rails", KeyHash: hash, CreatedAt: at})

	if strings.Contains(buf.String(), hash) {
		t.Errorf("log output contains the key hash:\n%s", buf.String())
	}
	for _, want := range []string{"id=3", "region_id=1", "name=obacloud"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log output missing %q:\n%s", want, buf.String())
		}
	}
}

func TestNormalizeName(t *testing.T) {
	t.Parallel()

	valid := []struct {
		in   string
		want string
	}{
		{"obacloud", "obacloud"},
		{"  ob\x1b[2Jacloud\n ", "ob[2Jacloud"},
		{strings.Repeat("a", apikey.MaxNameBytes), strings.Repeat("a", apikey.MaxNameBytes)},
		// 33 * 3 + 1 = 100 bytes
		{strings.Repeat("中", 33) + "a", strings.Repeat("中", 33) + "a"},
	}
	for _, tc := range valid {
		got, err := apikey.NormalizeName(tc.in)
		if err != nil {
			t.Errorf("NormalizeName(%q): unexpected err = %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"  \t\n ",
		"\x00\x07\x1b\x7f",
		strings.Repeat("a", apikey.MaxNameBytes+1),
		strings.Repeat("中", 34), // 102 bytes
	}
	for _, in := range invalid {
		got, err := apikey.NormalizeName(in)
		if !errors.Is(err, apikey.ErrInvalidName) {
			t.Errorf("NormalizeName(%q) = (%q, %v), want ErrInvalidName", in, got, err)
		}
	}
}
