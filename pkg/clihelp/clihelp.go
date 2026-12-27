// Package clihelp formats flynn / flynn-host command help. Root help lists
// parent commands; help for a parent lists its immediate children.
package clihelp

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Item is one command row in a help list.
type Item struct {
	Name string
	Desc string
}

// RewriteHelpList turns noun:help into noun --help and noun:list into noun
// (the bare command). flynn resource:list is flynn resource; flynn pg:help
// is flynn pg --help. Nested names keep the prefix (kafka:topics:help).
func RewriteHelpList(name string, args []string) (string, []string) {
	if name == "" {
		return name, args
	}
	if base, ok := strings.CutSuffix(name, ":help"); ok && base != "" {
		out := make([]string, 0, 1+len(args))
		out = append(out, "--help")
		out = append(out, args...)
		return base, out
	}
	if base, ok := strings.CutSuffix(name, ":list"); ok && base != "" {
		return base, args
	}
	return name, args
}

// StripHelp returns args without -h / --help. "--" stops scanning.
func StripHelp(args []string) []string {
	out := make([]string, 0, len(args))
	for i, a := range args {
		if a == "--" {
			return append(out, args[i:]...)
		}
		if a == "-h" || a == "--help" {
			continue
		}
		out = append(out, a)
	}
	return out
}

// Parents returns unique first-segment names (env from env:set, plugin from
// plugin:list). Names are sorted.
func Parents(all []string) []string {
	seen := make(map[string]struct{}, len(all))
	var out []string
	for _, n := range all {
		parent := n
		if i := strings.IndexByte(n, ':'); i >= 0 {
			parent = n[:i]
		}
		if _, ok := seen[parent]; ok {
			continue
		}
		seen[parent] = struct{}{}
		out = append(out, parent)
	}
	sort.Strings(out)
	return out
}

// HasChildren reports whether any name is parent plus a colon suffix.
func HasChildren(all []string, parent string) bool {
	if parent == "" {
		return false
	}
	prefix := parent + ":"
	for _, n := range all {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

// Children returns immediate child verbs under parent (the part after
// parent:). Grandchildren are omitted when an intermediate command exists
// (plugin:credentials:set is skipped if plugin:credentials is registered).
func Children(all []string, parent string) []string {
	if parent == "" {
		return nil
	}
	prefix := parent + ":"
	set := make(map[string]struct{}, len(all))
	for _, n := range all {
		set[n] = struct{}{}
	}
	var out []string
	for _, n := range all {
		rest, ok := strings.CutPrefix(n, prefix)
		if !ok || rest == "" {
			continue
		}
		if i := strings.IndexByte(rest, ':'); i >= 0 {
			if _, ok := set[prefix+rest[:i]]; ok {
				continue
			}
		}
		out = append(out, rest)
	}
	sort.Strings(out)
	return out
}

// ShortDescription is the first prose line of a docopt usage string.
func ShortDescription(usage string) string {
	for _, line := range strings.Split(usage, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		switch {
		case strings.HasPrefix(lower, "usage:"),
			strings.HasPrefix(lower, "options:"),
			strings.HasPrefix(lower, "example:"),
			strings.HasPrefix(lower, "examples:"),
			strings.HasPrefix(lower, "commands:"),
			strings.HasPrefix(line, "flynn-host "),
			strings.HasPrefix(line, "flynn "),
			strings.HasPrefix(line, "-"),
			strings.HasPrefix(line, "$"):
			continue
		}
		return firstSentence(line)
	}
	return ""
}

// firstSentence is line up to a dot that ends a word.
func firstSentence(line string) string {
	if first, _, ok := strings.Cut(line, ". "); ok && first != "" {
		return first
	}
	return strings.TrimSuffix(line, ".")
}

// CommandDescriptions maps the commands of a plugin's cli.doc string to their
// prose. A line is "\tcreate    CREATE DATABASE on this instance" or
// "\tent:org:create    Create an organization"; the keys are the name with
// colons and the name without the plugin's command, "org:create".
func CommandDescriptions(doc string) map[string]string {
	out := map[string]string{}
	in := false
	for _, line := range strings.Split(doc, "\n") {
		trim := strings.TrimSpace(line)
		lower := strings.ToLower(trim)
		if lower == "commands:" {
			in = true
			continue
		}
		if !in {
			continue
		}
		if trim == "" {
			continue
		}
		if strings.HasSuffix(lower, ":") && !strings.Contains(trim, " ") {
			break
		}
		name, desc := commandLine(trim)
		desc = firstSentence(desc)
		if desc == "" {
			continue
		}
		out[name] = desc
		if _, verb, ok := strings.Cut(name, ":"); ok && verb != "" && !strings.Contains(trim[:len(name)], " ") {
			out[verb] = desc
		}
	}
	return out
}

// commandWords is a command with the words "topics create" before its prose.
var commandWords = regexp.MustCompile(`^([a-z0-9:_-]+(?: [a-z0-9:_-]+)*)(?: {2,}|\t+)(\S.*)$`)

// commandLine splits a line of the command list. "topics create  Text" is the
// command topics:create; one space can end the name when it is a single word.
func commandLine(line string) (name, desc string) {
	if m := commandWords.FindStringSubmatch(line); m != nil {
		return strings.ReplaceAll(m[1], " ", ":"), m[2]
	}
	fields := strings.Fields(line)
	return fields[0], strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
}

// CommandDescription returns the prose of the command full, such as
// "ent:org:create", from the doc of the plugin that has the command name. The
// action "show" is what the plugin does without a verb.
func CommandDescription(doc, name, full string) string {
	descs := CommandDescriptions(doc)
	if d := descs[full]; d != "" {
		return d
	}
	verb := strings.TrimPrefix(full, name+":")
	if d := descs[verb]; d != "" {
		return d
	}
	if verb == "show" {
		return descs[name]
	}
	return ""
}

// FormatItems renders an aligned two-column command list.
func FormatItems(items []Item) string {
	return FormatItemsWidth(items, 8)
}

// NameColumnWidth is the name pad used by FormatItems (at least 8).
func NameColumnWidth(items []Item) int {
	width := 8
	for _, it := range items {
		if n := len(it.Name); n > width {
			width = n
		}
	}
	return width
}

// FormatItemsWidth is FormatItems with a minimum name column so a short
// list (Plugins: pg) can line up with a longer Commands list (whoami).
func FormatItemsWidth(items []Item, minWidth int) string {
	if len(items) == 0 {
		return ""
	}
	width := NameColumnWidth(items)
	if minWidth > width {
		width = minWidth
	}
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "  %-*s  %s\n", width, it.Name, it.Desc)
	}
	return b.String()
}
