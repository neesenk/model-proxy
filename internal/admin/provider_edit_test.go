package admin

import (
	"context"
	"errors"
	"testing"
	"time"

	"model-proxy/internal/appapi"
	configdomain "model-proxy/internal/config"
	"model-proxy/internal/configedit"
)

func TestEditConfigProviderReloadRetainsConfigLock(t *testing.T) {
	configFile := writeTestConfig(t)
	reloadStarted := make(chan struct{})
	releaseReload := make(chan struct{})
	service := New(Ports{
		ConfigFile: func() string { return configFile },
		HomeDir:    func() string { return t.TempDir() },
		Reload: func(string) error {
			close(reloadStarted)
			<-releaseReload
			return errors.New("reload failed")
		},
	})

	editDone := make(chan error, 1)
	go func() {
		editDone <- service.EditConfig(appapi.EditRequest{
			Kind: "provider",
			Name: "zhipu",
			Data: map[string]any{"billing": "pay-as-you-go"},
		})
	}()
	<-reloadStarted

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	lockErr := configedit.WithConfigLockContext(ctx, configFile, func() error {
		return errors.New("config lock acquired during provider reload")
	})
	cancel()
	close(releaseReload)
	editErr := <-editDone

	if !errors.Is(lockErr, context.DeadlineExceeded) {
		t.Errorf("lock probe during reload = %v, want context deadline while the mutation owns the lock", lockErr)
	}
	if editErr == nil || editErr.Error() != "reload failed" {
		t.Errorf("edit error = %v, want reload failed", editErr)
	}
}

// TestAccountsRedactsProxyURL: /api/accounts carries each provider's
// configured proxy without its userinfo — the Accounts page reads it to say
// whose setting a dead proxy is.
func TestAccountsRedactsProxyURL(t *testing.T) {
	service := New(Ports{
		ConfigFile: func() string { return writeTestConfig(t) },
		HomeDir:    func() string { return t.TempDir() },
		ProviderConfigs: func() map[string]configdomain.Provider {
			return map[string]configdomain.Provider{
				"zhipu": {Provider: "zhipu", ProxyURL: "http://user:secret@127.0.0.1:7897"},
				"codex": {Provider: "codex"},
			}
		},
	})
	got := map[string]appapi.ProviderAccounts{}
	for _, p := range service.Accounts() {
		got[p.Name] = p
	}
	if got["zhipu"].ProxyURL != "http://127.0.0.1:7897" {
		t.Errorf("zhipu proxy_url = %q, want the redacted URL", got["zhipu"].ProxyURL)
	}
	if got["codex"].ProxyURL != "" {
		t.Errorf("codex proxy_url = %q, want empty (inherits)", got["codex"].ProxyURL)
	}
}
