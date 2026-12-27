// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	"github.com/kubermatic-labs/sonic-operator/internal/switchlet"
)

func TestSupervisorUpgraderFetch(t *testing.T) {
	content := []byte("a switchlet")
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write(content)
		case "/moved":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/other":
			_, _ = w.Write([]byte("something else"))
		case "/file":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	fetch := func(t *testing.T, url string) (string, error) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(root, artifact.ContentDir, "blobs", digest), (&supervisorUpgrader{root: root}).Fetch(t.Context(), url, digest)
	}
	for _, path := range []string{"/ok?sig=url-secret", "/moved"} {
		blob, err := fetch(t, server.URL+path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if got, err := os.ReadFile(blob); err != nil || string(got) != string(content) {
			t.Fatalf("%s: %q %v", path, got, err)
		}
	}
	if _, err := fetch(t, server.URL+"/other"); !errors.Is(err, switchlet.ErrUpgradeDigest) {
		t.Fatalf("other bytes: %v", err)
	}
	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachable.Close()
	for _, url := range []string{server.URL + "/missing?sig=url-secret", server.URL + "/file?sig=url-secret", unreachable.URL + "/x?sig=url-secret", "http://user:url-secret@192.0.2.1/", "ftp://192.0.2.1/url-secret"} {
		blob, err := fetch(t, url)
		if err == nil || strings.Contains(err.Error(), "url-secret") {
			t.Errorf("%s: %v", url, err)
		}
		if _, err := os.Stat(blob); err == nil {
			t.Errorf("%s: something was stored", url)
		}
	}
}

func TestRunningDigestIsTheProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got, err := runningDigest(); err != nil || got != hex.EncodeToString(sum[:]) {
		t.Fatalf("%s %v", got, err)
	}
}
