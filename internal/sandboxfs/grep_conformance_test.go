package sandboxfs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func grepCandidates(t *testing.T) []string {
	t.Helper()
	if env := os.Getenv("TOBEE_GREP_BINS"); env != "" {
		var out []string
		for _, b := range strings.FieldsFunc(env, func(r rune) bool { return r == ',' || r == ':' }) {
			if b = strings.TrimSpace(b); b != "" {
				out = append(out, b)
			}
		}
		return out
	}

	seen := map[string]bool{}
	var out []string
	for _, b := range []string{"grep", "/usr/bin/grep", "/bin/grep", "ggrep"} {
		path, err := exec.LookPath(b)
		if err != nil || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, b)
	}
	return out
}

func TestGrepConformance(t *testing.T) {
	cands := grepCandidates(t)
	if len(cands) == 0 {
		t.Skip("no grep binary found")
	}
	orig := GrepBin
	t.Cleanup(func() { GrepBin = orig })

	for _, bin := range cands {
		t.Run(bin, func(t *testing.T) {
			GrepBin = bin
			version, err := exec.Command(bin, "--version").Output()
			if err != nil {
				t.Skipf("%s will not run: %v", bin, err)
			}
			first, _, _ := strings.Cut(strings.TrimSpace(string(version)), "\n")
			t.Logf("%s: %s", bin, first)

			if err := grepSelfTest(); err != nil {
				if os.Getenv("TOBEE_GREP_BINS") == "" {
					t.Skipf("%s is not a usable grep (BusyBox lacks -I): %v", bin, err)
				}
				t.Fatalf("%s was named in TOBEE_GREP_BINS but is not usable: %v", bin, err)
			}
			t.Run("confines symlinks", func(t *testing.T) { assertGrepConfines(t) })
			t.Run("trims the path prefix", func(t *testing.T) { assertGrepPaths(t) })
		})
	}
}

func assertGrepConfines(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "leak.md"), []byte("CANARY out of bounds\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "inside.md"), []byte("CANARY in bounds\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "leak.md"), filepath.Join(root, "linkfile.md")); err != nil {
		t.Fatal(err)
	}

	fs := &FS{Root: root, MaxFileSize: 1 << 20}
	hits, err := fs.Grep(context.Background(), GrepOptions{Pattern: "CANARY"})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("no hits at all; the fixture or the parser is wrong")
	}
	for _, h := range hits {
		if strings.Contains(h.Text, "out of bounds") {
			t.Fatalf("%s followed a symlink out of the sandbox: %s:%d %q",
				GrepBin, h.Path, h.Line, h.Text)
		}
		if strings.HasPrefix(h.Path, "/") || strings.Contains(h.Path, "..") {
			t.Fatalf("%s returned a path outside the scope: %q", GrepBin, h.Path)
		}
	}
}

func assertGrepPaths(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "deep.md"), []byte("x\nneedle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fs := &FS{Root: root, MaxFileSize: 1 << 20}
	hits, err := fs.Grep(context.Background(), GrepOptions{Pattern: "needle"})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("got %d hits, want 1: %+v", len(hits), hits)
	}
	if got := hits[0].Path; got != "sub/deep.md" {
		t.Fatalf("path = %q, want %q", got, "sub/deep.md")
	}
	if hits[0].Line != 2 {
		t.Fatalf("line = %d, want 2", hits[0].Line)
	}
	if hits[0].Text != "needle" {
		t.Fatalf("text = %q, want %q", hits[0].Text, "needle")
	}
}
