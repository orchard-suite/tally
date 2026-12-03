package ship

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/orchard-suite/tally/internal/agents"
)

// ReadInstalled reads the plugins Claude Code has installed from its own
// record of installs, installed_plugins.json: each is keyed
// <plugin>@<marketplace> and holds one entry a scope it is installed in.
// It reads a plugin's name, its marketplace, and its version, and from the
// newest install's folder the skills and commands it lists to the agent
// (Listings). Where it is on disk is never posted. A missing file is a
// machine with no plugins.
func ReadInstalled(path string) (agents.Installed, error) {
	out := agents.Installed{Plugins: []agents.InstalledPlugin{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var v struct {
		Plugins map[string][]struct {
			Version     string `json:"version"`
			InstallPath string `json:"installPath"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return out, err
	}
	for key, installs := range v.Plugins {
		if len(installs) == 0 {
			continue
		}
		name, marketplace, _ := strings.Cut(key, "@")
		if name == "" {
			continue
		}
		// The newest version among its scopes: one machine, one plugin.
		version, folder := "", ""
		for _, i := range installs {
			if i.Version > version {
				version, folder = i.Version, i.InstallPath
			}
		}
		out.Plugins = append(out.Plugins, agents.InstalledPlugin{Name: name, Marketplace: marketplace, Version: version, Skills: Listings(name, folder)})
	}
	sort.Slice(out.Plugins, func(a, b int) bool {
		if out.Plugins[a].Name != out.Plugins[b].Name {
			return out.Plugins[a].Name < out.Plugins[b].Name
		}
		return out.Plugins[a].Marketplace < out.Plugins[b].Marketplace
	})
	if len(out.Plugins) > agents.MaxInstalled {
		out.Plugins = out.Plugins[:agents.MaxInstalled]
	}
	return out, nil
}

// Listings are the skills and commands a plugin in folder lists to the
// agent, each with the tokens its listing takes: its name as the agent
// calls it, <plugin>:<skill>, and its description, at three characters a
// token, as Claude Code's own count of a session's context reckons it. A
// skill is skills/<name>/SKILL.md, a command commands/<name>.md; the name in
// a skill's front matter wins over its folder's. No folder, or one that
// cannot be read, lists nothing.
func Listings(plugin, folder string) []agents.Listing {
	if folder == "" {
		return nil
	}
	var files []string
	skills, _ := filepath.Glob(filepath.Join(folder, "skills", "*", "SKILL.md"))
	commands, _ := filepath.Glob(filepath.Join(folder, "commands", "*.md"))
	files = append(skills, commands...)
	seen := map[string]bool{}
	var out []agents.Listing
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		fm := frontMatter(string(b))
		name := fm["name"]
		if name == "" {
			if filepath.Base(f) == "SKILL.md" {
				name = filepath.Base(filepath.Dir(f))
			} else {
				name = strings.TrimSuffix(filepath.Base(f), ".md")
			}
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		chars := len(plugin) + 1 + len(name) + len(fm["description"]) + len(fm["when_to_use"])
		out = append(out, agents.Listing{Name: name, Tokens: int64((chars + 2) / 3)})
		if len(out) == agents.MaxListings {
			break
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

// frontMatter is a Markdown file's top-level front matter values as text: a
// value on its key's line, or on the indented lines that follow it, joined
// by spaces, with its quotes and block marker taken off.
func frontMatter(text string) map[string]string {
	out := map[string]string{}
	rest, ok := strings.CutPrefix(strings.TrimLeft(text, "\ufeff"), "---")
	if !ok {
		return out
	}
	block, _, ok := strings.Cut(rest, "\n---")
	if !ok {
		return out
	}
	key := ""
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if key != "" {
				out[key] = strings.TrimSpace(out[key] + " " + strings.TrimSpace(line))
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			key = ""
			continue
		}
		key = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if v == ">" || v == "|" || v == ">-" || v == "|-" {
			v = ""
		}
		out[key] = v
	}
	for k, v := range out {
		out[k] = strings.Trim(v, `"'`)
	}
	return out
}
