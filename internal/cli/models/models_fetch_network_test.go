package models

import (
	"context"
	"model-proxy/internal/providerbuild"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestListArkAgentPlanModelIDs_DeadProxy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	credDir := filepath.Join(home, ".model-proxy")
	os.MkdirAll(credDir, 0o700)
	os.WriteFile(filepath.Join(credDir, "volcengine_apikey.json"),
		[]byte(`{"api_key":"ark","access_key":"AK","secret_key":"SK"}`), 0o600)
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := dead.Listener.Addr().String()
	dead.Close()
	t.Setenv("HTTPS_PROXY", "http://"+addr)
	t.Setenv("HTTP_PROXY", "http://"+addr)
	// Empty AK/SK: the legacy single-account file (on disk, with AK/SK) feeds
	// the signed call, which then dies on the dead proxy.
	_, err := providerbuild.ListArkAgentPlanModelIDs(context.Background(), "volcengine", "", "", "")
	if err == nil {
		t.Error("listArkAgentPlanModelIDs (dead proxy): want error, got nil")
	}
}
