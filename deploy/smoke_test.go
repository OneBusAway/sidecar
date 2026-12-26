package deploy

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSmokeScript_StripsTrailingSlash(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("deploy/smoke.sh requires a POSIX shell environment")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not found: %v", err)
	}
	if _, curlErr := exec.LookPath("curl"); curlErr != nil {
		t.Skipf("curl not found: %v", curlErr)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /api/v1/regions/1/alerts.pb", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	script := filepath.Join("..", "deploy", "smoke.sh")
	for _, base := range []string{srv.URL, srv.URL + "/", srv.URL + "///"} {
		out, runErr := exec.CommandContext(t.Context(), shPath, script, base).CombinedOutput()
		if runErr != nil {
			t.Fatalf("smoke.sh %q failed: %v\n%s", base, runErr, out)
		}
		if !strings.Contains(string(out), "ok   /healthz -> 200") {
			t.Fatalf("smoke.sh %q unexpected output:\n%s", base, out)
		}
	}
}

func TestSmokeScript_WaitsForRequiredRegion(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("deploy/smoke.sh requires a POSIX shell environment")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not found: %v", err)
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skipf("curl not found: %v", err)
	}

	for _, tc := range []struct {
		name  string
		ready bool
	}{
		{name: "initial sync finishes", ready: true},
		{name: "region stays unavailable", ready: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			mux := http.NewServeMux()
			for _, path := range []string{"/healthz", "/admin"} {
				mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
			}
			mux.HandleFunc("GET /api/v1/regions/0/alerts.pb", func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 1 && tc.ready {
					w.WriteHeader(http.StatusOK)
					return
				}
				http.NotFound(w, r)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			script := filepath.Join("..", "deploy", "smoke.sh")
			out, err := exec.CommandContext(t.Context(), shPath, script, srv.URL, "--require-region", "0", "--attempts", "2").CombinedOutput()
			if tc.ready && err != nil || !tc.ready && err == nil {
				t.Errorf("script returned %v with ready=%v, output:\n%s", err, tc.ready, out)
			}
			if got := calls.Load(); got != 2 {
				t.Errorf("region 0 checked %d times, want 2; output:\n%s", got, out)
			}
		})
	}
}
