package gateway

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReadRegistryRecursiveGrant(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "proj")
	child := filepath.Join(root, "pkg")
	args := map[string]any{"query": "test"}
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name      string
		recursive bool
		readOnly  bool
		roots     []string
		wantErr   bool
		wantChild bool
	}{
		{"legacy exact read-only", false, true, []string{root}, false, false},
		{"legacy exact write", false, false, []string{root}, false, false},
		{"legacy wildcard", false, true, []string{"*"}, false, true},
		{"recursive read-only", true, true, []string{root}, false, true},
		{"recursive write", true, false, []string{root}, true, false},
		{"recursive wildcard", true, true, []string{"*"}, true, false},
		{"recursive mixed wildcard", true, true, []string{root, "*"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := map[string]any{
				"id": "g-1", "tool": "echo", "schema_hash": hash, "roots": tc.roots, "read_only": tc.readOnly,
				"arguments_hash": Fingerprint(args), "session": "s1", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			}
			if tc.recursive {
				grant["recursive"] = true
			}
			body, err := json.Marshal(map[string]any{
				"version": 1,
				"servers": map[string]any{"test": map[string]any{
					"source": Source{Path: filepath.Join(dir, "source.json"), Format: "json", Keys: []string{"test"}},
					"grants": []any{grant},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "gateway.json")
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
			reg, err := ReadRegistry(path)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidRecursiveGrant) {
					t.Fatalf("expected invalid_recursive_grant, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			server := reg.Servers["test"]
			if _, ok := server.Allowed("echo", hash, root, "s1", args); !ok {
				t.Fatal("grant denied at its root")
			}
			if _, ok := server.Allowed("echo", hash, child, "s1", args); ok != tc.wantChild {
				t.Fatalf("descendant allowed = %v, want %v", ok, tc.wantChild)
			}
		})
	}
}

func TestGrantCoversRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "proj")
	child := filepath.Join(root, "pkg")
	const recursive = true
	for _, tc := range []struct {
		name      string
		granted   string
		request   string
		recursive bool
		want      bool
	}{
		{"exact root", root, root, false, true},
		{"exact grant rejects descendant", root, child, false, false},
		{"recursive root", root, root, recursive, true},
		{"direct descendant", root, child, recursive, true},
		{"deep descendant", root, filepath.Join(child, "deep"), recursive, true},
		{"dot-prefixed directory", root, filepath.Join(root, "..pkg"), recursive, true},
		{"sibling prefix", root, filepath.Join(parent, "project-other"), recursive, false},
		{"parent", root, parent, recursive, false},
		{"volume root", filepath.VolumeName(root) + string(filepath.Separator), child, recursive, true},
		{"case follows platform", root, filepath.Join(parent, "PROJ", "pkg"), recursive, runtime.GOOS == "windows"},
		{"legacy wildcard", "*", child, false, true},
		{"recursive wildcard", "*", child, recursive, false},
		{"empty call root", root, "", recursive, false},
		{"empty call root with wildcard", "*", "", false, false},
		{"empty grant root", "", child, recursive, false},
		{"unclean stored grant root", root + string(filepath.Separator) + "..", child, recursive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := Grant{Roots: []string{tc.granted}, ReadOnly: true, Recursive: tc.recursive}
			if got := grant.coversRoot(tc.request); got != tc.want {
				t.Fatalf("coversRoot(%q) = %v, want %v", tc.request, got, tc.want)
			}
		})
	}
	if (Grant{ReadOnly: true, Recursive: true}).coversRoot(child) {
		t.Fatal("empty root list covered a descendant")
	}
}

func TestGrantCoversRootWindowsVolumes(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path volumes")
	}
	grant := Grant{Roots: []string{`C:\Work\Project`}, ReadOnly: true, Recursive: true}
	for root, want := range map[string]bool{
		`c:\work\project`:      true,
		`c:\work\project\pkg`:  true,
		`C:\Work\ProjectOther`: false,
		`D:\Work\Project\pkg`:  false,
		`C:Work\Project\pkg`:   false,
	} {
		if got := grant.coversRoot(root); got != want {
			t.Errorf("coversRoot(%q) = %v, want %v", root, got, want)
		}
	}
}

func TestServerAllowedRecursiveGrant(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "proj")
	child := filepath.Join(root, "pkg")
	args := map[string]any{"query": "test"}
	grant := Grant{
		ID: "g-1", Tool: "echo", SchemaHash: strings.Repeat("a", 64), Roots: []string{root}, ReadOnly: true, Recursive: true,
		ArgumentsHash: Fingerprint(args), Session: "s1", ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	for _, tc := range []struct {
		name          string
		tool, schema  string
		root, session string
		args          any
		expiresAt     string
		want          bool
	}{
		{"exact", grant.Tool, grant.SchemaHash, root, grant.Session, args, grant.ExpiresAt, true},
		{"descendant", grant.Tool, grant.SchemaHash, child, grant.Session, args, grant.ExpiresAt, true},
		{"wrong tool", "other", grant.SchemaHash, child, grant.Session, args, grant.ExpiresAt, false},
		{"wrong schema", grant.Tool, strings.Repeat("b", 64), child, grant.Session, args, grant.ExpiresAt, false},
		{"wrong root", grant.Tool, grant.SchemaHash, filepath.Join(dir, "project-other"), grant.Session, args, grant.ExpiresAt, false},
		{"wrong session", grant.Tool, grant.SchemaHash, child, "s2", args, grant.ExpiresAt, false},
		{"wrong arguments", grant.Tool, grant.SchemaHash, child, grant.Session, map[string]any{"query": "other"}, grant.ExpiresAt, false},
		{"expired", grant.Tool, grant.SchemaHash, child, grant.Session, args, "2000-01-01T00:00:00Z", false},
		{"invalid expiry", grant.Tool, grant.SchemaHash, child, grant.Session, args, "invalid", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := grant
			candidate.ExpiresAt = tc.expiresAt
			server := Server{Grants: []Grant{candidate}}
			got, ok := server.Allowed(tc.tool, tc.schema, tc.root, tc.session, tc.args)
			if ok != tc.want || (ok && got.ID != grant.ID) {
				t.Fatalf("Allowed = (%q, %v), want match %v", got.ID, ok, tc.want)
			}
		})
	}
}

func TestPoolGrantRejectsInvalidRecursion(t *testing.T) {
	p := NewPool(filepath.Join(t.TempDir(), "gateway.json"), nil)
	for _, opts := range []GrantOptions{
		{Tool: "echo", Recursive: true, Roots: []string{t.TempDir()}},
		{Tool: "echo", Recursive: true, ReadOnly: true, Roots: []string{"*"}},
	} {
		if _, err := p.Grant("test", opts); !errors.Is(err, ErrInvalidRecursiveGrant) {
			t.Fatalf("Pool.Grant(%+v) = %v, want ErrInvalidRecursiveGrant", opts, err)
		}
	}
}

func TestPoolRecursiveGrantResolvesLinks(t *testing.T) {
	p, dir, _ := poolFixture(t, false)
	project := filepath.Join(dir, "proj")
	deep := filepath.Join(project, "pkg", "deep")
	out := filepath.Join(dir, "project-other")
	for _, path := range []string{deep, filepath.Join(out, "deep")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	grantAlias := filepath.Join(dir, "grant-alias")
	insideLink := filepath.Join(project, "inside")
	escapingLink := filepath.Join(project, "outside")
	createCWDDirectoryAlias(t, grantAlias, project)
	createCWDDirectoryAlias(t, insideLink, deep)
	createCWDDirectoryAlias(t, escapingLink, out)
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatal(err)
	}
	unresolved := filepath.Join(escapingLink, "missing")
	if _, err := p.Grant("test", GrantOptions{Tool: "echo", ReadOnly: true, Recursive: true, Roots: []string{unresolved}}); !errors.Is(err, ErrInvalidRecursiveGrant) {
		t.Fatalf("recursive grant accepted unresolved root: %v", err)
	}
	grant, err := p.Grant("test", GrantOptions{Tool: "echo", ReadOnly: true, Recursive: true, Roots: []string{grantAlias}})
	if err != nil {
		t.Fatal(err)
	}
	if !grant.Recursive || len(grant.Roots) != 1 || grant.Roots[0] != canonicalPath(project) {
		t.Fatalf("grant did not store the resolved root: %+v", grant)
	}
	call := func(root string) error {
		_, _, err := p.Call(t.Context(), CallRequest{
			Server: "test", Tool: "echo", Root: root, Session: "s1", ExpectedSchemaHash: grant.SchemaHash,
			Arguments: map[string]any{"message": "test"},
		})
		return err
	}
	for _, root := range []string{project, grantAlias, deep, insideLink} {
		if err := call(root); err != nil {
			t.Fatalf("call from %q: %v", root, err)
		}
	}
	for _, root := range []string{dir, out, escapingLink, filepath.Join(escapingLink, "deep"), unresolved} {
		if err := call(root); !errors.Is(err, ErrApproval) {
			t.Fatalf("call from %q: got %v, want ErrApproval", root, err)
		}
	}
	missing := filepath.Join(project, "missing")
	if _, err := p.Grant("test", GrantOptions{Tool: "echo", ReadOnly: true, Roots: []string{missing}}); err != nil {
		t.Fatalf("legacy exact grant for a missing path: %v", err)
	}
	if err := call(missing); err != nil {
		t.Fatalf("legacy exact call for a missing path: %v", err)
	}
	if err := os.Rename(project, filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	createCWDDirectoryAlias(t, project, out)
	if err := call(project); !errors.Is(err, ErrApproval) {
		t.Fatalf("replacement link moved the authorized subtree: %v", err)
	}
}
