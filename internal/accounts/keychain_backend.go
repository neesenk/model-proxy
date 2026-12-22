package accounts

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/zalando/go-keyring"
)

// keychainServiceName is the OS keychain service namespace shared by all
// model-proxy credential entries.
const keychainServiceName = "model-proxy"

var (
	// errKeychainNotFound reports that the credential entry does not exist in
	// the keychain.
	errKeychainNotFound = errors.New("credential not found")
	// errKeychainUnavailable reports that the OS keychain backend cannot be
	// reached. Fail-closed: callers surface it instead of falling back silently.
	errKeychainUnavailable = errors.New("credential store unavailable")
	// errKeychainEntryTooLarge reports that the blob exceeds the OS keychain
	// backend's entry size ceiling (darwin ~3000 bytes, windows 2560 bytes).
	errKeychainEntryTooLarge = errors.New("credential entry too large for keychain backend")
)

// atomicWriteFile writes via a unique temp file in the target directory plus
// fsync and rename, preventing truncation on crash during credential rotations
// (docs/engineering/pitfalls.md #18). The mode is always 0600: every file this
// package writes may carry credentials.
func atomicWriteFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Remove(path + ".tmp")
	return nil
}

type keychainServiceProvider interface {
	Set(service, user string, password []byte) error
	Get(service, user string) ([]byte, error)
	Delete(service, user string) error
}

var keychainOps keychainServiceProvider = realKeychainProvider{}

type realKeychainProvider struct{}

const (
	maxDarwinEntryBytes  = 3000
	maxWindowsEntryBytes = 2560
)

func maxKeychainEntrySize() int {
	switch runtime.GOOS {
	case "windows":
		return maxWindowsEntryBytes
	case "darwin":
		return maxDarwinEntryBytes
	default:
		return math.MaxInt
	}
}

func mapKeyringErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, keyring.ErrNotFound):
		return errKeychainNotFound
	case errors.Is(err, keyring.ErrSetDataTooBig):
		return errKeychainEntryTooLarge
	case errors.Is(err, keyring.ErrUnsupportedPlatform):
		return errKeychainUnavailable
	default:
		// Wrap without echoing any backend payload — only the error class.
		return errKeychainUnavailable
	}
}

// keychainOpTimeout bounds one OS keychain operation. The backends shell out
// (/usr/bin/security) or speak dbus with no context support, so a wedged
// secret service fails closed as errKeychainUnavailable instead of hanging.
var keychainOpTimeout = 30 * time.Second

func withKeychainTimeout(op func() error) error {
	done := make(chan error, 1)
	go func() { done <- op() }()
	select {
	case err := <-done:
		return err
	case <-time.After(keychainOpTimeout):
		return errKeychainUnavailable
	}
}

func withKeychainTimeoutGet(op func() ([]byte, error)) ([]byte, error) {
	type result struct {
		blob []byte
		err  error
	}
	done := make(chan result, 1)
	go func() { blob, err := op(); done <- result{blob, err} }()
	select {
	case r := <-done:
		return r.blob, r.err
	case <-time.After(keychainOpTimeout):
		return nil, errKeychainUnavailable
	}
}

func (realKeychainProvider) Set(service, user string, password []byte) error {
	if len(password) > maxKeychainEntrySize() {
		return errKeychainEntryTooLarge
	}
	return withKeychainTimeout(func() error {
		return mapKeyringErr(keyring.Set(service, user, string(password)))
	})
}

func (realKeychainProvider) Get(service, user string) ([]byte, error) {
	return withKeychainTimeoutGet(func() ([]byte, error) {
		s, err := keyring.Get(service, user)
		if err != nil {
			return nil, mapKeyringErr(err)
		}
		return []byte(s), nil
	})
}

func (realKeychainProvider) Delete(service, user string) error {
	return withKeychainTimeout(func() error {
		return mapKeyringErr(keyring.Delete(service, user))
	})
}

func keychainGet(key string) (string, error) {
	blob, err := keychainOps.Get(keychainServiceName, key)
	if err != nil {
		return "", err
	}
	return string(blob), nil
}

func keychainSet(key, value string) error {
	return keychainOps.Set(keychainServiceName, key, []byte(value))
}

func keychainDelete(key string) error {
	return keychainOps.Delete(keychainServiceName, key)
}
