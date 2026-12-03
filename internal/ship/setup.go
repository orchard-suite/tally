package ship

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/orchard-suite/tally/internal/agents"
)

// A Claude Code session writes what it loaded before its first request:
// attachments for the hooks that ran, the instruction files, the skill
// listing, and the tool servers' instructions, then the shape of the
// request itself, with the harness's version, its system text, and every
// tool it sends in full. The shipper keeps a digest and a size of each, and
// never the text.

// Setup is what one session loaded, gathered until its first request.
type Setup struct {
	Parts  []agents.SetupPart `json:"parts,omitempty"`
	Minute int64              `json:"minute,omitempty"`
	// Done is set at the first request: what came after is the session's
	// work, not its setup.
	Done bool `json:"done,omitempty"`
	// Sent is set once tally took it.
	Sent bool `json:"sent,omitempty"`
}

var (
	markAttachment = []byte(`"type":"attachment"`)
	markShape      = []byte(`"type":"api-request-shape"`)
	markAnswer     = []byte(`"type":"assistant"`)
)

type startEntry struct {
	Type       string    `json:"type"`
	Timestamp  time.Time `json:"timestamp"`
	Version    string    `json:"version"`
	Attachment *struct {
		Type      string `json:"type"`
		Content   string `json:"content"`
		HookEvent string `json:"hookEvent"`
		Command   string `json:"command"`
		Files     []struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		} `json:"files"`
		AddedNames  []string `json:"addedNames"`
		AddedBlocks []string `json:"addedBlocks"`
	} `json:"attachment"`
	Shape *struct {
		System []struct {
			Text string `json:"text"`
		} `json:"system"`
		Tools []json.RawMessage `json:"tools"`
	} `json:"shape"`
}

// started reads a line written before the session's first request into
// its setup, and says whether the line was one.
func started(line []byte, c *Conv) bool {
	if c.Setup != nil && c.Setup.Done {
		return false
	}
	answer := bytes.Contains(line, markAnswer)
	if !answer && !bytes.Contains(line, markAttachment) && !bytes.Contains(line, markShape) {
		return false
	}
	var e startEntry
	if json.Unmarshal(line, &e) != nil {
		return false
	}
	if c.Setup == nil {
		c.Setup = &Setup{}
	}
	s := c.Setup
	if e.Type == "assistant" {
		// The first answer ends the setup even when no shape came before
		// it: Claude Code does not always write one, and what comes after
		// is the session's work, reloads after compaction too. Such a
		// session knows its harness and nothing of its system or tools.
		s.Parts = append(s.Parts, agents.SetupPart{Kind: agents.PartHarness, Name: "claude-code", Digest: sum(e.Version)})
		if s.Minute == 0 && !e.Timestamp.IsZero() {
			s.Minute = e.Timestamp.UTC().Truncate(time.Minute).Unix()
		}
		s.Done = true
		s.Parts = dedupe(s.Parts)
		return false
	}
	add := func(kind, name, text, digestOf string) {
		if name == "" {
			return
		}
		if len(name) > 200 {
			name = name[:200]
		}
		s.Parts = append(s.Parts, agents.SetupPart{Kind: kind, Name: name, Digest: sum(digestOf), Tokens: tokens(text)})
	}
	switch {
	case e.Type == "attachment" && e.Attachment != nil:
		a := e.Attachment
		switch a.Type {
		case "hook_success":
			// A hook's words change by the day, so it is known by its command
			// and changes by its size.
			name := a.HookEvent + ": " + a.Command
			add(agents.PartHook, name, a.Content, name)
		case "instructions":
			for _, f := range a.Files {
				add(agents.PartInstructions, f.Path, f.Content, f.Content)
			}
		case "skill_listing":
			for _, l := range listing(a.Content) {
				name, _, _ := strings.Cut(strings.TrimPrefix(l, "- "), ": ")
				add(agents.PartSkill, name, l, l)
			}
		case "mcp_instructions_delta":
			for i, name := range a.AddedNames {
				if i < len(a.AddedBlocks) {
					add(agents.PartServer, name, a.AddedBlocks[i], a.AddedBlocks[i])
				}
			}
		default:
			return true
		}
		if s.Minute == 0 && !e.Timestamp.IsZero() {
			s.Minute = e.Timestamp.UTC().Truncate(time.Minute).Unix()
		}
	case e.Type == "api-request-shape" && e.Shape != nil:
		add(agents.PartHarness, "claude-code", "", e.Version)
		var system strings.Builder
		for _, b := range e.Shape.System {
			system.WriteString(b.Text)
		}
		// The system text names the working folder and the day, so it is
		// known by its size alone.
		add(agents.PartSystem, "system", system.String(), "")
		// A tool server's tools come and go together, so the server is one
		// part: its tools' definitions, in name order.
		served := map[string][]string{}
		var servers []string
		for _, raw := range e.Shape.Tools {
			var t struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &t) != nil {
				continue
			}
			server, ok := toolServer(t.Name)
			if !ok {
				add(agents.PartTool, t.Name, string(raw), string(raw))
				continue
			}
			if served[server] == nil {
				servers = append(servers, server)
			}
			served[server] = append(served[server], t.Name+"\x00"+string(raw))
		}
		for _, server := range servers {
			defs := served[server]
			sort.Strings(defs)
			all := strings.Join(defs, "\n")
			add(agents.PartTool, server, all, all)
		}
		if !e.Timestamp.IsZero() {
			s.Minute = e.Timestamp.UTC().Truncate(time.Minute).Unix()
		}
		s.Done = true
		s.Parts = dedupe(s.Parts)
	default:
		return false
	}
	return true
}

// toolServer is the server an MCP tool's name says it comes from:
// mcp__<server>__<tool>.
func toolServer(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, "mcp__")
	if !ok {
		return "", false
	}
	server, _, ok := strings.Cut(rest, "__")
	if !ok || server == "" {
		return "", false
	}
	return "mcp__" + server, true
}

// listing splits a skill listing into its entries: each starts "- ", and a
// line that does not continues the one before.
func listing(content string) []string {
	var out []string
	for _, l := range strings.Split(content, "\n") {
		switch {
		case strings.HasPrefix(l, "- "):
			out = append(out, l)
		case len(out) > 0:
			out[len(out)-1] += "\n" + l
		}
	}
	return out
}

// dedupe keeps one part of each kind and name, summing the tokens of one
// that came twice: a hook that ran twice wrote twice.
func dedupe(parts []agents.SetupPart) []agents.SetupPart {
	type key struct{ kind, name string }
	at := map[key]int{}
	var out []agents.SetupPart
	for _, p := range parts {
		k := key{p.Kind, p.Name}
		if i, ok := at[k]; ok {
			out[i].Tokens += p.Tokens
			continue
		}
		at[k] = len(out)
		out = append(out, p)
	}
	return out
}

// Digest is one digest of every part, so sessions that loaded the same
// things share it.
func (s *Setup) Digest() string {
	parts := append([]agents.SetupPart(nil), s.Parts...)
	sort.Slice(parts, func(a, b int) bool {
		if parts[a].Kind != parts[b].Kind {
			return parts[a].Kind < parts[b].Kind
		}
		return parts[a].Name < parts[b].Name
	})
	b, _ := json.Marshal(parts)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:16])
}

func sum(s string) string {
	if s == "" {
		return ""
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// tokens is about how many tokens text takes: four bytes to a token.
func tokens(text string) int64 { return int64(len(text)+3) / 4 }
