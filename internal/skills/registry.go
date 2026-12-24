package skills

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

//go:embed builtin/*.md
var builtinFS embed.FS

// Skill represents a declarative domain SOP + trigger keywords + dynamically bound local tools.
type Skill struct {
	Name        string
	Description string
	Triggers    []string
	Tools       []string
	Body        string
	Source      string // "builtin" or filesystem path
}

// Registry loads built-in and optional external skills for progressive disclosure.
type Registry struct {
	skills map[string]*Skill
}

// NewRegistry loads all built-in embedded skills and optionally overlays skills from externalDir.
func NewRegistry(externalDir string) (*Registry, error) {
	r := &Registry{skills: make(map[string]*Skill)}
	entries, err := builtinFS.ReadDir("builtin")
	if err != nil {
		return nil, fmt.Errorf("read builtin skills: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		raw, err := builtinFS.ReadFile("builtin/" + e.Name())
		if err != nil {
			return nil, err
		}
		sk, err := ParseMarkdown(string(raw), "builtin/"+e.Name())
		if err != nil {
			return nil, err
		}
		r.skills[sk.Name] = sk
	}

	if strings.TrimSpace(externalDir) != "" {
		if err := r.LoadDir(externalDir); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// LoadDir overlays or adds .md skills from a filesystem directory (hot-override support).
func (r *Registry) LoadDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read skills dir %q: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sk, err := ParseMarkdown(string(raw), p)
		if err != nil {
			return err
		}
		r.skills[sk.Name] = sk
	}
	return nil
}

// Get retrieves a skill by name.
func (r *Registry) Get(name string) (*Skill, bool) {
	sk, ok := r.skills[strings.TrimSpace(name)]
	return sk, ok
}

// Names returns sorted skill names (deterministic order for KV-cache stability).
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.skills))
	for k := range r.skills {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// RenderIndex renders the compact Level-1 catalog (1 line per skill) for static system prompts.
func (r *Registry) RenderIndex() string {
	names := r.Names()
	if len(names) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## Available Domain Skills (Progressive Disclosure)\n")
	for _, n := range names {
		sk := r.skills[n]
		fmt.Fprintf(&sb, "- `%s`: %s\n", sk.Name, sk.Description)
	}
	return strings.TrimSpace(sb.String())
}

// Match selects the best-matching skill for a domain policy or task instruction (score >= 2 triggers).
func (r *Registry) Match(text string) *Skill {
	lower := strings.ToLower(text)
	var best *Skill
	bestScore := 0
	for _, name := range r.Names() {
		sk := r.skills[name]
		score := 0
		for _, trig := range sk.Triggers {
			if trig != "" && strings.Contains(lower, strings.ToLower(trig)) {
				score++
			}
		}
		if score > bestScore && score >= 2 {
			bestScore = score
			best = sk
		}
	}
	return best
}

// ParseMarkdown parses a Markdown skill file with minimal YAML frontmatter (zero external deps).
func ParseMarkdown(raw, source string) (*Skill, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "---") {
		return nil, fmt.Errorf("skill %s missing YAML frontmatter", source)
	}
	rest := strings.TrimPrefix(trimmed, "---")
	rest = strings.TrimLeft(rest, "\r\n")
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return nil, fmt.Errorf("skill %s missing closing --- frontmatter delimiter", source)
	}
	fm := rest[:idx]
	body := strings.TrimSpace(rest[idx+4:])

	sk := &Skill{Body: body, Source: source}
	for _, line := range strings.Split(fm, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		colon := strings.Index(line, ":")
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		switch key {
		case "name":
			sk.Name = strings.Trim(val, `"'`)
		case "description":
			sk.Description = strings.Trim(val, `"'`)
		case "triggers":
			sk.Triggers = parseStringList(val)
		case "tools":
			sk.Tools = parseStringList(val)
		}
	}
	if sk.Name == "" {
		return nil, fmt.Errorf("skill %s missing required frontmatter field 'name'", source)
	}
	return sk, nil
}

func parseStringList(val string) []string {
	var out []string
	if err := json.Unmarshal([]byte(val), &out); err == nil {
		return out
	}
	val = strings.Trim(val, "[]")
	for _, part := range strings.Split(val, ",") {
		p := strings.Trim(strings.TrimSpace(part), `"'`)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
