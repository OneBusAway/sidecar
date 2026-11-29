package deploy

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
