package sandboxfs

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	grepTimeout   = 20 * time.Second
	grepMaxOutput = 512 * 1024
	grepMaxLimit  = 200
)

var GrepBin = "grep"

type GrepOptions struct {
	Pattern string
	Dir     string
	Regexp  bool
	Loose   bool
	Word    bool
	Case    bool
	Context int
	Count   bool
	Limit   int
}

type GrepHit struct {
	Path    string
	Line    int
	Text    string
	Count   int
	Context bool
}

func (m *FS) Grep(ctx context.Context, o GrepOptions) ([]GrepHit, error) {
	if strings.TrimSpace(o.Pattern) == "" {
		return nil, fmt.Errorf("pattern is required")
	}

	root := m.Root
	if o.Dir != "" {
		abs, err := m.resolve(o.Dir)
		if err != nil {
			return nil, err
		}
		root = abs
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return nil, nil
	}

	limit := o.Limit
	if limit <= 0 || limit > grepMaxLimit {
		limit = grepMaxLimit
	}
	args, err := grepArgs(o, limit)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, grepTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, GrepBin, args...)

	cmd.Dir = root
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("grep: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("grep: %w (is %q installed?)", err, GrepBin)
	}
	hits := parseGrep(io.LimitReader(stdout, grepMaxOutput), o.Count, limit)
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		var ee *exec.ExitError
		if ok := asExitError(err, &ee); !ok || ee.ExitCode() != 1 {
			if ctx.Err() != nil {
				return hits, fmt.Errorf("grep: timed out after %s", grepTimeout)
			}
			return hits, fmt.Errorf("grep: %w", err)
		}
	}
	return hits, nil
}

// Only flags built here reach grep, and the pattern and path go after "--" so
// neither can be read as a flag.
func grepArgs(o GrepOptions, limit int) ([]string, error) {
	args := []string{
		"-r",
		"-s",
		"-I",
	}
	if o.Count {
		args = append(args, "-c")
	} else {
		args = append(args, "-n")
		if o.Context > 0 {
			args = append(args, "-C", strconv.Itoa(min(o.Context, 10)))
		}
		args = append(args, "-m", strconv.Itoa(limit))
	}
	if !o.Case {
		args = append(args, "-i")
	}
	if o.Word {
		args = append(args, "-w")
	}

	pattern := o.Pattern
	switch {
	case o.Loose:
		pattern = loosePattern(o.Pattern)
		args = append(args, "-E")
	case o.Regexp:
		args = append(args, "-E")
	default:
		args = append(args, "-F")
	}
	return append(args, "--", pattern, "."), nil
}

func loosePattern(q string) string {
	var parts []string
	for _, w := range strings.FieldsFunc(q, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '-' || r == '_'
	}) {
		parts = append(parts, regexp.QuoteMeta(w))
	}
	if len(parts) == 0 {
		return regexp.QuoteMeta(q)
	}
	return strings.Join(parts, "[-_[:space:]]*")
}

var grepLine = regexp.MustCompile(`^(.*?)([:-])([0-9]+)[:-](.*)$`)

func parseGrep(r io.Reader, counting bool, limit int) []GrepHit {
	var out []GrepHit
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() && len(out) < limit {
		line := strings.TrimPrefix(sc.Text(), "./")
		if counting {
			path, n, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			count, err := strconv.Atoi(n)
			if err != nil || count == 0 {
				continue
			}
			out = append(out, GrepHit{Path: path, Count: count})
			continue
		}
		mm := grepLine.FindStringSubmatch(line)
		if mm == nil {
			continue
		}
		num, err := strconv.Atoi(mm[3])
		if err != nil {
			continue
		}
		out = append(out, GrepHit{
			Path:    strings.TrimPrefix(mm[1], "./"),
			Line:    num,
			Text:    mm[4],
			Context: mm[2] == "-",
		})
	}
	return out
}

func (m *FS) MatchNames(phrase, relDir string, limit int) ([]string, error) {
	want := normalizeName(phrase)
	if want == "" {
		return nil, nil
	}
	files, err := m.List(relDir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		if strings.Contains(normalizeName(f), want) {
			out = append(out, f)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func normalizeName(p string) string {
	p = strings.TrimSuffix(p, filepath.Ext(p))
	var b strings.Builder
	for _, r := range strings.ToLower(p) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '/':
			b.WriteRune(r)
		}
	}
	return b.String()
}

var grepOnce sync.Once

// Runs a real search rather than reading the version: BusyBox grep has no -I and
// only fails when a search uses it.
func CheckGrep() error {
	out, err := exec.Command(GrepBin, "--version").Output()
	if err != nil {
		return fmt.Errorf("grep: %q is not runnable: %w", GrepBin, err)
	}
	version, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")

	if err := grepSelfTest(); err != nil {
		return fmt.Errorf("grep: %q (%s) does not behave as required: %w", GrepBin, version, err)
	}
	grepOnce.Do(func() {
		slog.Info("sandboxfs: grep ready", "bin", GrepBin, "version", version)
	})
	return nil
}

func grepSelfTest() error {
	dir, err := os.MkdirTemp("", "tobee-grep-*")
	if err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}

	for path, body := range map[string]string{
		"a.md":     "shopping list\nbread\n",
		"sub/b.md": "shopping_list again\n",
		"none.md":  "nothing to find here\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0o644); err != nil {
			return fmt.Errorf("temp file: %w", err)
		}
	}
	fs := &FS{Root: dir, MaxFileSize: 1 << 20}
	ctx := context.Background()

	hits, err := fs.Grep(ctx, GrepOptions{Pattern: "shopping list", Loose: true, Context: 1})
	if err != nil {
		return fmt.Errorf("line mode: %w", err)
	}
	var matched, ctxLines int
	for _, h := range hits {
		if h.Line == 0 {
			return fmt.Errorf("line mode: row for %q has no line number", h.Path)
		}
		if h.Context {
			ctxLines++
		} else {
			matched++
		}
	}
	if matched != 2 {
		return fmt.Errorf("line mode: matched %d files, want 2 (is -E or -i unsupported?)", matched)
	}
	if ctxLines == 0 {
		return fmt.Errorf("line mode: -C returned no surrounding lines")
	}

	counts, err := fs.Grep(ctx, GrepOptions{Pattern: "shopping", Count: true})
	if err != nil {
		return fmt.Errorf("counting mode: %w", err)
	}
	if len(counts) != 2 {
		return fmt.Errorf("counting mode: %d rows, want 2", len(counts))
	}
	for _, h := range counts {
		if h.Count == 0 {
			return fmt.Errorf("counting mode: %q came back with a zero count", h.Path)
		}
	}

	if _, err := fs.Grep(ctx, GrepOptions{Pattern: "zzz-no-such-text"}); err != nil {
		return fmt.Errorf("no-match search reported an error: %w", err)
	}
	return nil
}

func asExitError(err error, target **exec.ExitError) bool {
	for err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			*target = ee
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
