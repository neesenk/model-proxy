package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLoadNodeAndMapNode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("a: 1\nb:\n  c: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := LoadNode(path)
	if err != nil {
		t.Fatalf("LoadNode: %v", err)
	}
	if MapNode(root) == nil {
		t.Fatal("MapNode returned nil for mapping document")
	}
	if MapNode(nil) != nil {
		t.Error("MapNode(nil) must be nil")
	}
	if _, err := LoadNode(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Error("LoadNode missing file must error")
	}
	bad := filepath.Join(dir, "bad.yaml")
	_ = os.WriteFile(bad, []byte("a: [unclosed"), 0o600)
	if _, err := LoadNode(bad); err == nil {
		t.Error("LoadNode invalid YAML must error")
	}
}

func TestScalarHelpers(t *testing.T) {
	scalar := func(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: v} }

	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}

	// ChildMap finds existing, creates missing.
	sched := ChildMap(doc, "scheduling")
	if sched == nil || sched.Kind != yaml.MappingNode {
		t.Fatalf("ChildMap create: %v", sched)
	}
	if again := ChildMap(doc, "scheduling"); again != sched {
		t.Error("ChildMap must return the existing mapping")
	}
	if ChildMap(scalar("x"), "k") != nil {
		t.Error("ChildMap on scalar root must be nil")
	}

	// ChildMap promotes a bare null key in place instead of appending a
	// duplicate top-level key (web route editor regression: `routes:` with
	// only comments below produced "mapping key already defined").
	nullDoc := &yaml.Node{}
	if err := yaml.Unmarshal([]byte("routes:\n# comment\nother: 1\n"), nullDoc); err != nil {
		t.Fatal(err)
	}
	routes := ChildMap(nullDoc, "routes")
	if routes == nil || routes.Kind != yaml.MappingNode {
		t.Fatalf("ChildMap must promote the null routes key, got %v", routes)
	}
	if again := ChildMap(nullDoc, "routes"); again != routes {
		t.Error("ChildMap must reuse the promoted mapping")
	}
	SetChildNode(routes, "agent-free", MustEncode([]string{"opencode-go/space-bunny-free"}))
	encoded, err := yaml.Marshal(MapNode(nullDoc))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var roundtrip map[string]any
	if err := yaml.Unmarshal(encoded, &roundtrip); err != nil {
		t.Fatalf("promoted document must stay valid (no duplicate keys): %v\n%s", err, encoded)
	}
	if _, ok := roundtrip["routes"].(map[string]any)["agent-free"]; !ok {
		t.Errorf("agent-free route missing after roundtrip: %s", encoded)
	}
	if !strings.Contains(string(encoded), "# comment") {
		t.Errorf("comment under bare key must survive promotion: %s", encoded)
	}

	// ChildMap must return nil (not append a duplicate key) when the existing
	// key holds a non-mapping, non-null value.
	for _, raw := range []string{"routes: scalar-val\n", "routes: [a, b]\n"} {
		badDoc := &yaml.Node{}
		if err := yaml.Unmarshal([]byte(raw), badDoc); err != nil {
			t.Fatal(err)
		}
		if got := ChildMap(badDoc, "routes"); got != nil {
			t.Errorf("ChildMap(%q, routes) = %v, want nil", raw, got)
		}
		count := 0
		for i := 0; i+1 < len(MapNode(badDoc).Content); i += 2 {
			if MapNode(badDoc).Content[i].Value == "routes" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("ChildMap(%q) left %d 'routes' keys, want 1", raw, count)
		}
	}

	// SetChildScalar replace/append.
	SetChildScalar(sched, "a", "1")
	SetChildScalar(sched, "a", "9")
	if sched.Content[1].Value != "9" {
		t.Errorf("SetChildScalar replace: %v", sched.Content)
	}
	SetChildScalar(nil, "a", "1")

	// LookupChildMap never creates.
	if LookupChildMap(doc, "absent") != nil {
		t.Error("LookupChildMap must not create mappings")
	}
	if LookupChildMap(doc, "scheduling") != sched {
		t.Error("LookupChildMap must find existing mapping")
	}
	if LookupChildMap(nil, "k") != nil {
		t.Error("LookupChildMap(nil) must be nil")
	}

	// DeleteKey removes, keeps others.
	SetChildScalar(sched, "b", "2")
	DeleteKey(sched, "a")
	if len(sched.Content) != 2 || sched.Content[0].Value != "b" {
		t.Errorf("DeleteKey: content=%v", sched.Content)
	}
	DeleteKey(nil, "a")

	// SetChildNode replace/append.
	parent := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{scalar("a"), scalar("1")}}
	SetChildNode(parent, "a", scalar("9"))
	SetChildNode(parent, "c", scalar("3"))
	if parent.Content[1].Value != "9" || parent.Content[len(parent.Content)-1].Value != "3" {
		t.Errorf("SetChildNode: %v", parent.Content)
	}
	SetChildNode(nil, "k", scalar("v"))
}

func TestMustEncode(t *testing.T) {
	node := MustEncode([]string{"a", "b"})
	if node.Kind != yaml.SequenceNode || len(node.Content) != 2 {
		t.Errorf("MustEncode sequence: %v", node)
	}
	if MustEncode(nil).Tag != "!!null" {
		t.Error("MustEncode(nil) must be null tag")
	}
}

func TestWriteConfigValidated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("old: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reject := func(string, []byte) error { return os.ErrInvalid }
	if _, err := WriteConfigValidated(path, "new: true", reject); err == nil {
		t.Error("WriteConfigValidated must reject when validation fails")
	}
	accept := func(string, []byte) error { return nil }
	backup, err := WriteConfigValidated(path, "new: true", accept)
	if err != nil {
		t.Fatalf("WriteConfigValidated: %v", err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "new: true" {
		t.Errorf("written content = %q", data)
	}
	backupData, err := os.ReadFile(backup)
	if err != nil || string(backupData) != "old: true\n" {
		t.Errorf("backup content = %q, err=%v", backupData, err)
	}

	// AtomicWrite into a fresh nested directory.
	nested := filepath.Join(dir, "sub", "f.txt")
	if err := AtomicWrite(nested, []byte("hello")); err != nil {
		t.Fatalf("AtomicWrite: %v", err)
	}
	if b, _ := os.ReadFile(nested); string(b) != "hello" {
		t.Errorf("AtomicWrite content = %q", b)
	}

	// BackupConfig is best-effort for a missing source.
	BackupConfig(filepath.Join(dir, "missing"), filepath.Join(dir, "out.bak"))
	if _, err := os.Stat(filepath.Join(dir, "out.bak")); !os.IsNotExist(err) {
		t.Error("BackupConfig must skip missing source")
	}

	if got := BackupPath("/tmp/x/config.yaml"); filepath.Dir(got) != "/tmp/x/.model-proxy/back" {
		t.Errorf("BackupPath = %q", got)
	}
}

// Regression (pitfalls #18): AtomicWrite used a fixed ".tmp" name shared by
// every writer. The daemon's Web editor and CLI commands are separate
// processes writing the same config.yaml — one rename could carry away
// another process's half-written temp file. Writers must use unique temp
// names so concurrent writes can't corrupt each other, and no temp leftovers
// may remain.
func TestAtomicWrite_ConcurrentWritersUniqueTemps(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	if err := AtomicWrite(target, []byte("initial")); err != nil {
		t.Fatal(err)
	}
	const writers, rounds = 8, 40
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		payload := strings.Repeat(fmt.Sprintf("writer-%d\n", w), 256)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				if err := AtomicWrite(target, []byte(payload)); err != nil {
					t.Errorf("write: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	first := lines[0]
	for i, line := range lines {
		if line != first {
			t.Fatalf("line %d differs — concurrent writers interleaved", i)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temp leftover: %s", e.Name())
		}
	}
}
