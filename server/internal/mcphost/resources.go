package mcphost

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/runyanjake/tobee/internal/scope"
)

const maxPinnedBytes = 32 * 1024

type ResourceInfo struct {
	Server      string
	URI         string
	Template    bool
	Name        string
	Description string
	Pinned      bool
}

type Pinned struct {
	URI  string
	Text string
}

func capabilities(c *conn) *mcp.ServerCapabilities {
	if init := c.session.InitializeResult(); init != nil {
		return init.Capabilities
	}
	return nil
}

func (h *Host) refreshResources(ctx context.Context, c *conn) error {
	if caps := capabilities(c); caps == nil || caps.Resources == nil {
		return nil
	}
	var res []*mcp.Resource
	for r, err := range c.session.Resources(ctx, nil) {
		if err != nil {
			return fmt.Errorf("mcphost: list resources on %s: %w", c.name, err)
		}
		res = append(res, r)
	}
	var tmpl []*mcp.ResourceTemplate
	for t, err := range c.session.ResourceTemplates(ctx, nil) {
		if err != nil {
			return fmt.Errorf("mcphost: list resource templates on %s: %w", c.name, err)
		}
		tmpl = append(tmpl, t)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].URI < res[j].URI })
	h.mu.Lock()
	c.resources, c.templates = res, tmpl
	h.mu.Unlock()
	return nil
}

func pinned(r *mcp.Resource) bool {
	return r.Annotations != nil && r.Annotations.Priority > 0
}

func pinPriority(r *mcp.Resource) float64 {
	if r.Annotations == nil {
		return 0
	}
	return r.Annotations.Priority
}

func (h *Host) Resources() []ResourceInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []ResourceInfo
	for _, c := range h.sortedConns() {
		for _, r := range c.resources {
			out = append(out, ResourceInfo{Server: c.name, URI: r.URI, Name: r.Name,
				Description: r.Description, Pinned: pinned(r) && c.opts.Trusted})
		}
		for _, t := range c.templates {
			out = append(out, ResourceInfo{Server: c.name, URI: t.URITemplate, Template: true,
				Name: t.Name, Description: t.Description})
		}
	}
	return out
}

func (h *Host) Pinned(ctx context.Context) ([]Pinned, error) {
	type ref struct {
		c        *conn
		uri      string
		priority float64
	}
	h.mu.RLock()
	var refs []ref
	for _, c := range h.sortedConns() {
		if !c.opts.Trusted {
			continue
		}
		for _, r := range c.resources {
			if pinned(r) {
				refs = append(refs, ref{c, r.URI, pinPriority(r)})
			}
		}
	}
	h.mu.RUnlock()
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].priority > refs[j].priority })

	var out []Pinned
	total := 0
	for _, r := range refs {
		text, err := h.read(ctx, r.c, r.uri)
		if err != nil {
			return out, err
		}
		if total+len(text) > maxPinnedBytes {
			slog.Warn("mcphost: pinned resources exceed the cap; dropping the rest",
				"at", r.uri, "cap_bytes", maxPinnedBytes)
			break
		}
		total += len(text)
		out = append(out, Pinned{URI: r.uri, Text: text})
	}
	return out, nil
}

// A #L fragment is applied here and never sent on: MCP has no range parameter.
func (h *Host) ReadResource(ctx context.Context, uri string) (string, error) {
	base, ranges, err := cutRanges(uri)
	if err != nil {
		return "", err
	}
	c := h.owner(base)
	if c == nil {
		return "", fmt.Errorf("no server provides %q", base)
	}
	text, err := h.read(ctx, c, base)
	if err != nil {
		return "", err
	}
	if len(ranges) > 0 {
		text = sliceRanges(base, text, ranges)
	}
	return truncate(text), nil
}

func cutRanges(uri string) (string, []LineRange, error) {
	base, frag, ok := strings.Cut(uri, "#")
	if !ok || strings.TrimSpace(frag) == "" {
		return uri, nil, nil
	}
	var out []LineRange
	for _, part := range strings.Split(frag, ",") {
		part = strings.TrimSpace(part)
		if !strings.HasPrefix(part, "L") && !strings.HasPrefix(part, "l") {
			return "", nil, fmt.Errorf("unknown fragment %q: use #L<line> or #L<from>-<to>, comma-separated", frag)
		}
		nums := strings.SplitN(part[1:], "-", 2)
		from, err := strconv.Atoi(strings.TrimSpace(nums[0]))
		if err != nil || from < 1 {
			return "", nil, fmt.Errorf("bad line number in %q", part)
		}
		to := from
		if len(nums) == 2 {
			if to, err = strconv.Atoi(strings.TrimSpace(nums[1])); err != nil || to < from {
				return "", nil, fmt.Errorf("bad range in %q", part)
			}
		}
		out = append(out, LineRange{From: from, To: to})
	}
	return base, out, nil
}

type LineRange struct {
	From int
	To   int
}

func (r LineRange) String() string {
	if r.From == r.To {
		return fmt.Sprintf("L%d", r.From)
	}
	return fmt.Sprintf("L%d-%d", r.From, r.To)
}

func sliceRanges(base, text string, ranges []LineRange) string {
	lines := strings.Split(text, "\n")
	var b strings.Builder
	for _, r := range ranges {
		from, to := r.From, r.To
		if to > len(lines) {
			to = len(lines)
		}
		if from > len(lines) || to < from {
			fmt.Fprintf(&b, "%s#%s  (file has %d lines)\n", base, r.String(), len(lines))
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s#%s\n%s\n", base, LineRange{From: from, To: to}.String(),
			strings.Join(lines[from-1:to], "\n"))
	}
	return strings.TrimRight(b.String(), "\n")
}

func (h *Host) owner(uri string) *conn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var best *conn
	bestLen := 0
	for _, c := range h.sortedConns() {
		for _, r := range c.resources {
			if r.URI == uri {
				return c
			}
		}
		for _, t := range c.templates {
			prefix, _, _ := strings.Cut(t.URITemplate, "{")
			if prefix != "" && strings.HasPrefix(uri, prefix) && len(prefix) > bestLen {
				best, bestLen = c, len(prefix)
			}
		}
	}
	return best
}

func (h *Host) read(ctx context.Context, c *conn, uri string) (string, error) {
	params := &mcp.ReadResourceParams{URI: uri}
	if c.opts.Trusted {
		if sc, ok := scope.From(ctx); ok {
			params.Meta = mcp.Meta{scope.MetaKey: sc.ToMeta()}
		}
	}
	res, err := c.session.ReadResource(ctx, params)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", uri, err)
	}
	parts := make([]string, 0, len(res.Contents))
	for _, rc := range res.Contents {
		if rc == nil {
			continue
		}
		if rc.Text != "" {
			parts = append(parts, rc.Text)
		} else if len(rc.Blob) > 0 {
			parts = append(parts, fmt.Sprintf("[binary: %s, %d bytes]", rc.MIMEType, len(rc.Blob)))
		}
	}
	return strings.Join(parts, "\n"), nil
}

func (h *Host) sortedConns() []*conn {
	out := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}
