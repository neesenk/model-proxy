package archtest

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestCredentialStoreKeychainImportContract pins the closed credential-storage
// boundary: only internal/accounts may import OS-keychain machinery
// (zalando/go-keyring and its backend drivers). Every other package must reach
// keychain storage through internal/accounts, so the backend stays swappable
// from one place.
func TestCredentialStoreKeychainImportContract(t *testing.T) {
	const ownerDir = "internal/accounts"

	forbidden := map[string]bool{
		"github.com/zalando/go-keyring": true,
		"github.com/godbus/dbus/v5":     true,
		"github.com/danieljoos/wincred": true,
	}

	root := repoRoot(t)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".worktree", "testdata", "vendor", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		relDir := filepath.ToSlash(filepath.Dir(rel))
		inOwner := relDir == ownerDir

		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if perr != nil {
			t.Errorf("parse %s: %v", rel, perr)
			return nil
		}
		for _, imp := range f.Imports {
			importPath := strings.Trim(imp.Path.Value, `"`)
			if forbidden[importPath] && !inOwner {
				t.Errorf("%s imports keychain package %q outside %s — route credential I/O through %s",
					filepath.ToSlash(rel), importPath, ownerDir, ownerDir)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
