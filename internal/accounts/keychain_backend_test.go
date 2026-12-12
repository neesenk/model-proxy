package accounts

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

func withMockedKeyring(t *testing.T) {
	t.Helper()
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
}

func TestAtomicWriteFileRoundTripAndCleanup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pool.json")
	staleTmp := path + ".tmp"
	if err := os.WriteFile(staleTmp, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFile(path, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatalf("atomicWriteFile: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != `{"version":1}` {
		t.Fatalf("ReadFile = (%q, %v)", got, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("perm = %o, want 0600", perm)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Errorf("stale .tmp file should be removed, stat err = %v", err)
	}
}

func TestAtomicWriteFileErrorsFailClosed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-dir", "pool.json")
	if err := atomicWriteFile(missing, []byte(`{}`), 0o600); err == nil {
		t.Fatal("expected error for missing parent dir")
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "blocked")
	if err := os.MkdirAll(filepath.Join(target, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFile(target, []byte(`{}`), 0o600); err == nil {
		t.Fatal("expected rename error over non-empty dir")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "blocked" {
		t.Errorf("failed atomicWriteFile left temp files behind: %v", entries)
	}
}

func TestRealKeychainProviderRoundTrip(t *testing.T) {
	withMockedKeyring(t)
	p := realKeychainProvider{}

	if err := p.Set(keychainServiceName, "acct", []byte("secret")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := p.Get(keychainServiceName, "acct")
	if err != nil || string(got) != "secret" {
		t.Fatalf("Get after Set = (%q, %v)", got, err)
	}
	if err := p.Delete(keychainServiceName, "acct"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := p.Get(keychainServiceName, "acct"); !errors.Is(err, errKeychainNotFound) {
		t.Fatalf("Get after Delete = %v, want errKeychainNotFound", err)
	}
	if err := p.Delete(keychainServiceName, "acct"); !errors.Is(err, errKeychainNotFound) {
		t.Fatalf("idempotent Delete = %v, want errKeychainNotFound", err)
	}
}

func TestMapKeyringErr(t *testing.T) {
	cases := []struct {
		in   error
		want error
	}{
		{nil, nil},
		{keyring.ErrNotFound, errKeychainNotFound},
		{keyring.ErrSetDataTooBig, errKeychainEntryTooLarge},
		{keyring.ErrUnsupportedPlatform, errKeychainUnavailable},
		{errors.New("dbus: connection refused"), errKeychainUnavailable},
	}
	for _, tc := range cases {
		if got := mapKeyringErr(tc.in); !errors.Is(got, tc.want) && got != tc.want {
			t.Errorf("mapKeyringErr(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
	if got := mapKeyringErr(keyring.ErrNotFound); got != errKeychainNotFound {
		t.Errorf("mapKeyringErr(ErrNotFound) = %v, want identity errKeychainNotFound", got)
	}
}

func TestKeychainTimeoutWrapper(t *testing.T) {
	orig := keychainOpTimeout
	keychainOpTimeout = 10 * time.Millisecond
	t.Cleanup(func() { keychainOpTimeout = orig })

	release := make(chan struct{})
	opReturned := make(chan struct{})
	if err := withKeychainTimeout(func() error {
		defer close(opReturned)
		<-release
		return nil
	}); !errors.Is(err, errKeychainUnavailable) {
		t.Errorf("wedged op = %v, want errKeychainUnavailable after timeout", err)
	}
	close(release)
	select {
	case <-opReturned:
	case <-time.After(time.Second):
		t.Fatal("op goroutine did not exit after release")
	}

	// Run prompt-success checks with a generous timeout so GC/scheduler jitter
	// under -race cannot falsely trip errKeychainUnavailable.
	keychainOpTimeout = time.Second
	sentinel := errors.New("backend class")
	if err := withKeychainTimeout(func() error { return sentinel }); !errors.Is(err, sentinel) {
		t.Errorf("prompt op error = %v, want pass-through", err)
	}
	blob, err := withKeychainTimeoutGet(func() ([]byte, error) { return []byte("v"), nil })
	if err != nil || string(blob) != "v" {
		t.Errorf("prompt get = (%q, %v), want pass-through", blob, err)
	}
	keychainOpTimeout = 10 * time.Millisecond
	releaseGet := make(chan struct{})
	getReturned := make(chan struct{})
	if _, err := withKeychainTimeoutGet(func() ([]byte, error) {
		defer close(getReturned)
		<-releaseGet
		return nil, nil
	}); !errors.Is(err, errKeychainUnavailable) {
		t.Errorf("wedged get = %v, want errKeychainUnavailable after timeout", err)
	}
	close(releaseGet)
	select {
	case <-getReturned:
	case <-time.After(time.Second):
		t.Fatal("get goroutine did not exit after release")
	}
}

func TestRealKeychainProviderOversizedBlobRejected(t *testing.T) {
	if maxKeychainEntrySize() >= 1<<20 {
		t.Skipf("platform keychain entry cap %d >= 1MiB", maxKeychainEntrySize())
	}
	withMockedKeyring(t)
	p := realKeychainProvider{}
	big := make([]byte, maxKeychainEntrySize()+1)
	if err := p.Set(keychainServiceName, "big", big); !errors.Is(err, errKeychainEntryTooLarge) {
		t.Fatalf("Set(oversized) = %v, want errKeychainEntryTooLarge", err)
	}
}

func TestKeychainEntryRoundTripAndErrorMapping(t *testing.T) {
	withMockedKeyring(t)
	if err := keychainSet("prov/abc/api_key", "secret"); err != nil {
		t.Fatalf("keychainSet: %v", err)
	}
	got, err := keychainGet("prov/abc/api_key")
	if err != nil || got != "secret" {
		t.Fatalf("keychainGet after Set = (%q, %v)", got, err)
	}
	if err := keychainDelete("prov/abc/api_key"); err != nil {
		t.Fatalf("keychainDelete: %v", err)
	}
	if _, err := keychainGet("prov/abc/api_key"); !errors.Is(err, errKeychainNotFound) {
		t.Fatalf("keychainGet after Delete = %v, want errKeychainNotFound", err)
	}

	keyring.MockInitWithError(errors.New("backend down"))
	defer keyring.MockInit()
	if err := keychainSet("k", "v"); !errors.Is(err, errKeychainUnavailable) {
		t.Fatalf("keychainSet on failing backend = %v", err)
	}
	if _, err := keychainGet("k"); !errors.Is(err, errKeychainUnavailable) {
		t.Fatalf("keychainGet on failing backend = %v", err)
	}
	if err := keychainDelete("k"); !errors.Is(err, errKeychainUnavailable) {
		t.Fatalf("keychainDelete on failing backend = %v", err)
	}
}
