package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/server/internal/llm"
	"github.com/runyanjake/tobee/server/internal/mcpserver"
	"github.com/runyanjake/tobee/server/internal/session"
)

const (
	sharedRoot = "shared"
	uriPrefix  = "memory://"

	reservedDir = ".tobee"

	lessonsPath      = reservedDir + "/lessons.md"
	lessonsMaxBytes  = 1024
	lessonsMaxPerRun = 3
	lessonLineMax    = 200

	manifestURI       = uriPrefix + "user/.files"
	manifestMaxFiles  = 50
	manifestMaxBytes  = 1024
	conversationsRoot = reservedDir + "/conversations"
)

const lessonsPreamble = "What earlier turns learned by failing. Guidance, not fact — " +
	"check with a tool before relying on any of it."

func New(instructions string, fs *sandboxfs.FS) *mcpserver.Server {
	srv := mcpserver.New("memory", instructions)
	srv.AddResourceTemplate(mcpserver.ResourceTemplate{
		URITemplate: uriPrefix + "{scope}/{+path}",
		Name:        "memory",
		Description: `Memory files. scope is "user" (the current user's tree) or "shared". ` +
			`memory_list and memory_grep return these URIs.`,
		MIMEType: "text/markdown",
		Read:     readResource(fs),
	})

	srv.AddResource(mcpserver.Resource{
		URI:         manifestURI,
		Name:        "files",
		Description: "The paths already saved in the user's memory. Names only, no contents.",
		MIMEType:    "text/markdown",
		Pinned:      true,

		PinPriority: 0.5,
		Read:        readManifest(fs),
	})

	srv.AddResource(mcpserver.Resource{
		URI:         uriPrefix + "user/" + lessonsPath,
		Name:        "lessons",
		Description: "What earlier turns learned from failing. Editable like any memory file.",
		MIMEType:    "text/markdown",
		Pinned:      true,

		PinPriority: 0.6,
		Read:        readLessons(fs),
	})

	srv.Add(mcpserver.Tool{
		Name: "write",
		Description: `Create or overwrite a memory file at exactly the path given. ` +
			`scope "user" (default) is the current user's files; "shared" is visible to everyone.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path":    {"type": "string", "description": "Path within the scope, e.g. INDEX.md or topics/food.md."},
				"content": {"type": "string", "description": "Full file contents."},
				"scope":   {"type": "string", "enum": ["user", "shared"], "description": "Default \"user\"."}
			},
			"required": ["path", "content"]
		}`),
		Handler: writeHandler(fs),
	})

	srv.Add(mcpserver.Tool{
		Name:        "append",
		Description: `Append to a memory file, creating it if needed. Prefer this over memory_write for lists and journals.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path":    {"type": "string", "description": "Path within the scope."},
				"content": {"type": "string", "description": "Text to append; include a leading newline if needed."},
				"scope":   {"type": "string", "enum": ["user", "shared"], "description": "Default \"user\"."}
			},
			"required": ["path", "content"]
		}`),
		Handler: appendHandler(fs),
	})

	srv.Add(mcpserver.Tool{
		Name:        "delete",
		Description: `Delete memory files. The user is asked to confirm before anything is deleted.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"uris": {"type": "array", "minItems": 1, "items": {"type": "string"}, "description": "memory:// URIs of the files, as memory_list returns them."}
			},
			"required": ["uris"]
		}`),
		Destructive: true,
		Handler:     deleteHandler(fs),
	})

	srv.Add(mcpserver.Tool{
		Name: "grep",
		Description: `Search memory with grep. The pattern is literal text unless you set regexp.

Files whose *name* matches are listed first, then matching lines as "<uri>:<line>  <text>".
loose=true lets a phrase match any spelling of it: "shopping list" also finds shopping_list.
count=true gives one row per file with its number of matches — use it to find where something lives.
context=N shows the lines either side, which often answers the question without a read.
dir narrows to a subtree. Saved conversations are left out unless history=true: they record what was said, not where facts live.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"pattern": {"type": "string", "description": "What to look for. Literal text unless regexp is true."},
				"loose":   {"type": "boolean", "description": "Let spaces, hyphens and underscores stand for each other."},
				"regexp":  {"type": "boolean", "description": "Treat the pattern as an extended regular expression."},
				"word":    {"type": "boolean", "description": "Whole words only."},
				"case":    {"type": "boolean", "description": "Case-sensitive. Insensitive by default."},
				"count":   {"type": "boolean", "description": "One row per file with its match count, instead of lines."},
				"context": {"type": "integer", "description": "Lines either side of each match, 0-10."},
				"dir":     {"type": "string", "description": "Only search under this path within the scope."},
				"history": {"type": "boolean", "description": "Also search saved conversations. Off by default."},
				"limit":   {"type": "integer", "description": "Max rows (default 20)."},
				"scope":   {"type": "string", "enum": ["user", "shared", "both"], "description": "Default \"both\"."}
			},
			"required": ["pattern"]
		}`),
		ReadOnly: true,
		Handler:  grepHandler(fs),
	})

	srv.Add(mcpserver.Tool{
		Name: "list",
		Description: `List memory files as memory:// URIs; read one with resources_read. Default scope is "both" (user + shared).

Pass name to list only files whose name matches, ignoring case, spaces, hyphens and underscores: name="Shopping List" finds shopping_list.md.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"dir":   {"type": "string", "description": "Optional subdirectory relative to the scope root"},
				"name":  {"type": "string", "description": "Only files whose name matches this phrase. Case, spaces and separators are ignored."},
				"scope": {"type": "string", "enum": ["user", "shared", "both"], "description": "Default \"both\"."}
			}
		}`),
		ReadOnly: true,
		Handler:  listHandler(fs),
	})
	return srv
}

type scopedRoot struct {
	Label string
	Dir   string
}

func writableRoot(ctx context.Context, scopeArg string) (scopedRoot, error) {
	switch scopeArg {
	case "", "user":
		s, ok := scope.From(ctx)
		if !ok || !s.HasUser() {
			return scopedRoot{}, fmt.Errorf(`user scope unavailable on this turn; pass scope="shared" instead`)
		}
		return scopedRoot{Label: "user", Dir: s.Dir()}, nil
	case "shared":
		return scopedRoot{Label: "shared", Dir: sharedRoot}, nil
	default:
		return scopedRoot{}, fmt.Errorf(`invalid scope %q (expected "user" or "shared")`, scopeArg)
	}
}

func readableRoots(ctx context.Context, scopeArg string) ([]scopedRoot, error) {
	switch scopeArg {
	case "", "both":
		roots := []scopedRoot{{Label: "shared", Dir: sharedRoot}}
		if s, ok := scope.From(ctx); ok && s.HasUser() {
			roots = append(roots, scopedRoot{Label: "user", Dir: s.Dir()})
		}
		return roots, nil
	case "user", "shared":
		r, err := writableRoot(ctx, scopeArg)
		if err != nil {
			return nil, err
		}
		return []scopedRoot{r}, nil
	default:
		return nil, fmt.Errorf(`invalid scope %q (expected "user", "shared", or "both")`, scopeArg)
	}
}

// sandboxfs only confines to the whole memory tree, so "../<other user>" must be
// stopped here.
func joinScope(root scopedRoot, p string) (string, error) {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return root.Dir, nil
	}
	c := path.Clean(p)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q leaves the %s scope", p, root.Label)
	}
	return root.Dir + "/" + c, nil
}

func uri(label, rel string) string { return uriPrefix + label + "/" + rel }

func resolveURI(ctx context.Context, u string) (string, error) {
	label, rel, ok := strings.Cut(strings.TrimPrefix(u, uriPrefix), "/")
	if !strings.HasPrefix(u, uriPrefix) || !ok || rel == "" {
		return "", fmt.Errorf("%q is not memory://<scope>/<path>", u)
	}
	root, err := writableRoot(ctx, label)
	if err != nil {
		return "", err
	}
	return joinScope(root, rel)
}

func readResource(fs *sandboxfs.FS) func(context.Context, string) (string, error) {
	return func(ctx context.Context, u string) (string, error) {
		full, err := resolveURI(ctx, u)
		if err != nil {
			return "", err
		}
		return fs.Read(full)
	}
}

func writeHandler(fs *sandboxfs.FS) mcpserver.Handler {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			Path    string `json:"path"`
			Content string `json:"content"`
			Scope   string `json:"scope"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("invalid args: %w", err)
		}
		root, err := writableRoot(ctx, in.Scope)
		if err != nil {
			return "", err
		}
		full, err := joinScope(root, in.Path)
		if err != nil {
			return "", err
		}
		if err := checkWritable(root, full); err != nil {
			return "", err
		}

		if clash := clashingPath(fs, root, full); clash != "" {
			return "", fmt.Errorf("%s already holds this: write there instead, or delete it first",
				uri(root.Label, clash))
		}
		if err := fs.Write(full, in.Content); err != nil {
			return "", err
		}
		return fmt.Sprintf("wrote %s (%d bytes)", uri(root.Label, strings.TrimPrefix(in.Path, "/")), len(in.Content)), nil
	}
}

func appendHandler(fs *sandboxfs.FS) mcpserver.Handler {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			Path    string `json:"path"`
			Content string `json:"content"`
			Scope   string `json:"scope"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("invalid args: %w", err)
		}
		root, err := writableRoot(ctx, in.Scope)
		if err != nil {
			return "", err
		}
		full, err := joinScope(root, in.Path)
		if err != nil {
			return "", err
		}
		if err := checkWritable(root, full); err != nil {
			return "", err
		}
		if err := fs.Append(full, in.Content); err != nil {
			return "", err
		}
		return fmt.Sprintf("appended to %s (%d bytes)", uri(root.Label, strings.TrimPrefix(in.Path, "/")), len(in.Content)), nil
	}
}

const maxGrepContext = 10

func grepHandler(fs *sandboxfs.FS) mcpserver.Handler {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			Pattern string `json:"pattern"`
			Loose   bool   `json:"loose"`
			Regexp  bool   `json:"regexp"`
			Word    bool   `json:"word"`
			Case    bool   `json:"case"`
			Count   bool   `json:"count"`
			Context int    `json:"context"`
			Dir     string `json:"dir"`
			History bool   `json:"history"`
			Limit   int    `json:"limit"`
			Scope   string `json:"scope"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("invalid args: %w", err)
		}
		roots, err := readableRoots(ctx, in.Scope)
		if err != nil {
			return "", err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 20
		}
		if in.Context > maxGrepContext {
			in.Context = maxGrepContext
		}

		var names, body strings.Builder
		remaining := limit
		for _, r := range roots {
			if remaining <= 0 {
				break
			}
			dir := r.Dir
			if p := strings.TrimSpace(in.Dir); p != "" {
				if dir, err = joinScope(r, p); err != nil {
					return "", err
				}
			}

			matched, _ := fs.MatchNames(in.Pattern, dir, remaining)
			for _, f := range matched {
				rel := scopeRel(r, f)
				if !in.History && reservedRel(rel) {
					continue
				}
				fmt.Fprintf(&names, "%s\n", uri(r.Label, rel))

				writeNamePreview(&names, fs, f)
				remaining--
			}

			hits, err := fs.Grep(ctx, sandboxfs.GrepOptions{
				Pattern: in.Pattern, Dir: dir, Regexp: in.Regexp, Loose: in.Loose,
				Word: in.Word, Case: in.Case, Context: in.Context, Count: in.Count,
				Limit: remaining,
			})
			if err != nil {
				return "", err
			}
			remaining -= renderGrep(&body, r, hits, in.Context > 0, in.History, remaining)
		}

		var out strings.Builder
		if names.Len() > 0 {
			out.WriteString("files whose name matches:\n")
			out.WriteString(names.String())
			if body.Len() > 0 {
				out.WriteString("\n")
			}
		}
		out.WriteString(body.String())
		if out.Len() == 0 {
			return "no matches", nil
		}
		return strings.TrimRight(out.String(), "\n"), nil
	}
}

func renderGrep(sb *strings.Builder, r scopedRoot, hits []sandboxfs.GrepHit, grouped, history bool, limit int) int {
	var own, archive []sandboxfs.GrepHit
	for _, h := range hits {
		if reservedRel(scopeRel(r, h.Path)) {
			if history {
				archive = append(archive, h)
			}
			continue
		}
		own = append(own, h)
	}

	used, lastPath := 0, ""
	for _, h := range append(own, archive...) {
		if used >= limit {
			break
		}
		u := uri(r.Label, scopeRel(r, h.Path))
		switch {
		case h.Count > 0:
			fmt.Fprintf(sb, "%s  %d match%s\n", u, h.Count, matchPlural(h.Count))
		case grouped:
			if u != lastPath {
				fmt.Fprintf(sb, "%s\n", u)
				lastPath = u
			}
			mark := ">"
			if h.Context {
				mark = " "
			}
			fmt.Fprintf(sb, "  %d%s %s\n", h.Line, mark, h.Text)
		default:
			fmt.Fprintf(sb, "%s:%d  %s\n", u, h.Line, strings.TrimSpace(h.Text))
		}
		if !h.Context {
			used++
		}
	}
	return used
}

const namePreviewLines = 12

func writeNamePreview(sb *strings.Builder, fs *sandboxfs.FS, path string) {
	body, err := fs.Read(path)
	if err != nil {
		return
	}
	body = strings.TrimRight(body, "\n")
	if body == "" {
		sb.WriteString("  (empty file)\n")
		return
	}
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if i >= namePreviewLines {
			more := len(lines) - namePreviewLines
			noun := "lines"
			if more == 1 {
				noun = "line"
			}
			fmt.Fprintf(sb, "  … %d more %s — read the file for the rest\n", more, noun)
			break
		}
		fmt.Fprintf(sb, "  %d  %s\n", i+1, line)
	}
}

func scopeRel(r scopedRoot, p string) string {
	return strings.TrimPrefix(strings.TrimPrefix(p, r.Dir), "/")
}

func matchPlural(n int) string {
	if n == 1 {
		return ""
	}
	return "es"
}

func listHandler(fs *sandboxfs.FS) mcpserver.Handler {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			Dir   string `json:"dir"`
			Name  string `json:"name"`
			Scope string `json:"scope"`
		}
		_ = json.Unmarshal(args, &in)
		roots, err := readableRoots(ctx, in.Scope)
		if err != nil {
			return "", err
		}
		var sb strings.Builder
		for _, r := range roots {
			start, err := joinScope(r, in.Dir)
			if err != nil {
				return "", err
			}
			files, err := fs.List(start)
			if err != nil {
				continue
			}
			if phrase := strings.TrimSpace(in.Name); phrase != "" {
				if files, err = fs.MatchNames(phrase, start, 0); err != nil {
					return "", err
				}
			}
			for _, f := range files {
				fmt.Fprintf(&sb, "%s\n", uri(r.Label, scopeRel(r, f)))
			}
		}
		out := strings.TrimRight(sb.String(), "\n")
		if out == "" {
			return "(empty)", nil
		}
		return out, nil
	}
}

func deleteHandler(fs *sandboxfs.FS) mcpserver.Handler {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			URIs []string `json:"uris"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("invalid args: %w", err)
		}
		var deleted, failed []string
		for _, u := range in.URIs {
			full, err := resolveURI(ctx, u)
			if err == nil {
				err = checkDeletable(full)
			}
			if err == nil {
				err = fs.Delete(full)
			}
			if err != nil {
				failed = append(failed, fmt.Sprintf("%s (%v)", u, err))
				continue
			}
			deleted = append(deleted, u)
		}
		var sb strings.Builder
		if len(deleted) > 0 {
			fmt.Fprintf(&sb, "deleted %s", strings.Join(deleted, ", "))
		}
		if len(failed) > 0 {
			if sb.Len() > 0 {
				sb.WriteString("; ")
			}
			fmt.Fprintf(&sb, "not deleted: %s", strings.Join(failed, ", "))
		}
		if len(deleted) == 0 {
			return "", fmt.Errorf("%s", sb.String())
		}
		return sb.String(), nil
	}
}

func ArchiveTranscript(fs *sandboxfs.FS, sess *session.Session, part []session.Exchange) (string, error) {
	current, size := sess.Transcript, 0
	if current != "" {
		body, _ := fs.Read(current)
		size = len(body)
	}
	for _, ex := range part {
		entry := ex.Markdown()
		if current == "" || !fits(fs, size+len(entry)) {
			continued := current != ""
			current = nextTranscriptPath(fs, sess.Person, sess.Started)
			entry = sess.Header(continued) + entry
			if !fits(fs, len(entry)) {
				entry = llm.Clip(entry, int(fs.MaxFileSize)-len("…[truncated]"))
			}
			size = 0
		}
		if err := fs.Append(current, entry); err != nil {
			return current, fmt.Errorf("memory: archive transcript: %w", err)
		}
		size += len(entry)
	}
	return current, nil
}

func fits(fs *sandboxfs.FS, n int) bool {
	return fs.MaxFileSize <= 0 || int64(n) <= fs.MaxFileSize
}

func nextTranscriptPath(fs *sandboxfs.FS, person string, started time.Time) string {
	dir := scope.UserScope{Person: person, User: person}.Dir()
	stamp := started.Local().Format("2006/01/02-1504")
	path := fmt.Sprintf("%s/%s/%s.md", dir, conversationsRoot, stamp)
	for i := 2; fs.Exists(path); i++ {
		path = fmt.Sprintf("%s/%s/%s-%d.md", dir, conversationsRoot, stamp, i)
	}
	return path
}

func readLessons(fs *sandboxfs.FS) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		s, ok := scope.From(ctx)
		if !ok || !s.HasUser() {
			return "", nil
		}
		body, err := fs.Read(path.Join(s.Dir(), lessonsPath))
		if err != nil || strings.TrimSpace(body) == "" {
			return "", nil
		}
		return "<lessons>\n" + lessonsPreamble + "\n" + strings.TrimSpace(body) + "\n</lessons>", nil
	}
}

func AppendLessons(fs *sandboxfs.FS, person string, lessons []string, now time.Time) error {
	if person == "" || len(lessons) == 0 {
		return nil
	}
	dir := scope.UserScope{Person: person, User: person}.Dir()
	file := path.Join(dir, lessonsPath)
	body, _ := fs.Read(file)

	stamp := now.Format("2006-01-02")
	lines := splitLines(body)

	seen := map[string]bool{}
	for _, l := range lines {
		seen[lessonKey(l)] = true
	}
	kept := 0
	for _, l := range lessons {
		if kept >= lessonsMaxPerRun {
			break
		}
		if l = strings.TrimSpace(strings.ReplaceAll(l, "\n", " ")); l == "" {
			continue
		}
		if len(l) > lessonLineMax {
			l = l[:lessonLineMax] + "…"
		}
		key := lessonKey("- " + stamp + " " + l)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		lines = append(lines, "- "+stamp+" "+l)
		kept++
	}
	return fs.Write(file, trimToBytes(lines, lessonsMaxBytes))
}

func lessonKey(line string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "-"))
	if len(s) > 10 && s[4] == '-' && s[7] == '-' {
		s = strings.TrimSpace(s[10:])
	}
	return strings.ToLower(strings.Join(strings.Fields(strings.Trim(s, ".")), " "))
}

func splitLines(body string) []string {
	var out []string
	for _, l := range strings.Split(body, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, strings.TrimRight(l, " \t"))
		}
	}
	return out
}

func trimToBytes(lines []string, max int) string {
	for {
		out := strings.Join(lines, "\n") + "\n"
		if len(out) <= max || len(lines) <= 1 {
			return out
		}
		lines = lines[1:]
	}
}

const manifestPreamble = "Files you have already saved for this user. " +
	"Before writing, check whether one of these is already the place for it — " +
	"read it and append rather than starting a second file for the same thing."

func readManifest(fs *sandboxfs.FS) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		s, ok := scope.From(ctx)
		if !ok || !s.HasUser() {
			return "", nil
		}
		dir := s.Dir()
		all, err := fs.List(dir)
		if err != nil {
			return "", nil
		}
		var files []string
		transcripts := 0
		for _, f := range all {
			rel := strings.TrimPrefix(strings.TrimPrefix(f, dir), "/")
			switch {
			case rel == "":
				continue
			case strings.HasPrefix(rel, conversationsRoot+"/"):
				transcripts++
			case reservedRel(rel) || strings.HasPrefix(rel, "."):
				continue
			default:
				files = append(files, rel)
			}
		}
		if len(files) == 0 && transcripts == 0 {
			return "", nil
		}
		if len(files) > manifestMaxFiles {
			files = append(files[:manifestMaxFiles], fmt.Sprintf("…and %d more", len(files)-manifestMaxFiles))
		}
		if transcripts > 0 {
			files = append(files, fmt.Sprintf("%s/ (%d saved conversation%s, readable but not writable)",
				conversationsRoot, transcripts, plural(transcripts)))
		}
		body := trimToBytes(files, manifestMaxBytes)
		return "<memory-files>\n" + manifestPreamble + "\n" + strings.TrimRight(body, "\n") + "\n</memory-files>", nil
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func clashingPath(fs *sandboxfs.FS, root scopedRoot, full string) string {
	if fs.Exists(full) {
		return ""
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(full, root.Dir), "/")
	if rel == "" {
		return ""
	}
	existing, err := fs.List(root.Dir)
	if err != nil {
		return ""
	}

	segments := strings.Split(path.Dir(rel), "/")
	for i := range segments {
		if segments[i] == "." || segments[i] == "" {
			continue
		}
		prefix := strings.Join(segments[:i+1], "/")
		if hit := matchStem(existing, root.Dir, prefix); hit != "" {
			return hit
		}
	}

	return matchStem(existing, root.Dir, rel)
}

func matchStem(existing []string, dir, target string) string {
	want := normalizeStem(target)
	if want == "" {
		return ""
	}
	for _, f := range existing {
		rel := strings.TrimPrefix(strings.TrimPrefix(f, dir), "/")
		if rel == "" || rel == target {
			continue
		}
		if normalizeStem(rel) == want {
			return rel
		}
	}
	return ""
}

func normalizeStem(p string) string {
	p = strings.TrimSuffix(p, path.Ext(p))
	var b strings.Builder
	for _, r := range strings.ToLower(p) {
		switch r {
		case '-', '_', ' ', '.':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func reservedRel(rel string) bool {
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	return rel == reservedDir || strings.HasPrefix(rel, reservedDir+"/")
}

// The reserved area is written by code only; no tool may rewrite the session
// record or lessons.
func checkWritable(root scopedRoot, full string) error {
	rel := strings.TrimPrefix(strings.TrimPrefix(full, root.Dir), "/")
	if reservedRel(rel) {
		return fmt.Errorf("%s is tobee's own area and is not writable; it holds the conversation record and what was learned",
			uri(root.Label, reservedDir+"/"))
	}
	return nil
}

func checkDeletable(full string) error {
	if underReserved(full) {
		return fmt.Errorf("this is in tobee's own area and is not deletable")
	}
	return nil
}

func underReserved(p string) bool {
	for _, seg := range strings.Split(strings.TrimPrefix(path.Clean("/"+p), "/"), "/") {
		if seg == reservedDir {
			return true
		}
	}
	return false
}

func MigrateReserved(fs *sandboxfs.FS) {
	files, err := fs.List("")
	if err != nil {
		slog.Warn("memory: reserved-area migration skipped", "err", err)
		return
	}

	shallow := map[string]bool{}
	for _, f := range files {
		if underReserved(f) {
			continue
		}
		if root, _, ok := legacyAt(f, 2); ok {
			shallow[root] = true
		}
	}
	moved := 0
	for _, f := range files {
		if underReserved(f) {
			continue
		}
		root, rest, ok := legacyAt(f, 2)
		if !ok {
			if root, rest, ok = legacyAt(f, 3); ok && shallow[path.Dir(root)] {
				ok = false
			}
		}
		if !ok {
			continue
		}
		target := root + "/" + reservedDir + "/" + rest
		if fs.Exists(target) {
			continue
		}
		if err := fs.Rename(f, target); err != nil {
			slog.Error("memory: could not protect an old file", "path", f, "err", err)
			continue
		}
		moved++
	}
	if moved > 0 {
		slog.Info("memory: moved code-owned files into the reserved area", "files", moved, "dir", reservedDir)
	}
}

func legacyAt(p string, depth int) (root, rest string, ok bool) {
	segs := strings.Split(p, "/")
	if len(segs) <= depth || segs[0] != "users" {
		return "", "", false
	}
	tail := strings.Join(segs[depth:], "/")
	switch {
	case tail == "lessons.md", strings.HasPrefix(tail, "conversations/"):
		return strings.Join(segs[:depth], "/"), tail, true
	}
	return "", "", false
}
