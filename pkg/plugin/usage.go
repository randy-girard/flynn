package plugin

import (
	"strings"
)

// DocoptUsage is the plugin cli.doc with colon form listed first and space
// form as a fallback. Flynn expands `flynn pg:psql` to argv ["pg", "psql"]
// before docopt, so both patterns must exist for parse and --help.
func (c *CLI) DocoptUsage() string {
	if c == nil {
		return ""
	}
	return ExpandCLIUsage(c)
}

// ExpandCLIUsage rewrites a plugin usage block so each command pattern exists
// in colon form (canonical) and space form (fallback). Existing lines that
// are not this plugin's command (for example `flynn addons:create`) are kept.
func ExpandCLIUsage(c *CLI) string {
	if c == nil || strings.TrimSpace(c.Doc) == "" {
		return ""
	}
	usage, rest, ok := cutUsageBlock(c.Doc)
	if !ok {
		return c.Doc
	}
	var colon, space []string
	seenColon := map[string]bool{}
	seenSpace := map[string]bool{}
	add := func(s string, dest *[]string, seen map[string]bool) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		*dest = append(*dest, s)
	}
	for _, p := range usagePatterns(usage) {
		cf, sf := usageForms(c, p)
		add(cf, &colon, seenColon)
		add(sf, &space, seenSpace)
	}
	if len(colon) == 0 {
		return c.Doc
	}
	var b strings.Builder
	for i, p := range colon {
		if i == 0 {
			b.WriteString("usage: ")
		} else {
			b.WriteString("       ")
		}
		b.WriteString(p)
		b.WriteByte('\n')
	}
	for _, p := range space {
		if seenColon[p] {
			continue
		}
		b.WriteString("       ")
		b.WriteString(p)
		b.WriteByte('\n')
	}
	b.WriteString(rest)
	return b.String()
}

// FoldColonBools copies canonical `pg:psql` docopt bools onto action tokens
// (`psql`) so MatchAction works whether argv was colon form or space form.
func FoldColonBools(c *CLI, bools map[string]bool) {
	if c == nil || bools == nil {
		return
	}
	for _, a := range c.Actions {
		if !bools[ColonName(c.Command, a.Name)] {
			continue
		}
		for _, p := range strings.Fields(a.Name) {
			bools[p] = true
		}
	}
	for _, alias := range []string{"list", "help"} {
		if bools[c.Command+":"+alias] {
			bools[alias] = true
		}
	}
}

func cutUsageBlock(doc string) (usage, rest string, ok bool) {
	lines := strings.Split(doc, "\n")
	if len(lines) == 0 || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(lines[0])), "usage:") {
		return "", doc, false
	}
	i := 1
	for i < len(lines) {
		if strings.TrimSpace(lines[i]) == "" {
			break
		}
		i++
	}
	return strings.Join(lines[:i], "\n"), strings.Join(lines[i:], "\n"), true
}

func usagePatterns(usage string) []string {
	var out []string
	for _, line := range strings.Split(usage, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trim), "usage:") {
			trim = strings.TrimSpace(trim[len("usage:"):])
		}
		if trim != "" {
			out = append(out, trim)
		}
	}
	return out
}

func usageForms(c *CLI, pattern string) (colon, space string) {
	pattern = strings.TrimSpace(pattern)
	command := ""
	if c != nil {
		command = c.Command
	}
	prefix := "flynn " + command
	if command == "" || pattern == prefix {
		return pattern, pattern
	}
	var verbs []string
	var tail string
	switch {
	case strings.HasPrefix(pattern, prefix+":"):
		verbs, tail = splitUsageVerbs(strings.TrimPrefix(pattern, prefix+":"), true)
	case strings.HasPrefix(pattern, prefix+" "):
		verbs, tail = splitUsageVerbs(strings.TrimPrefix(pattern, prefix+" "), false)
	default:
		return pattern, pattern
	}
	return colonPattern(c, verbs, tail), spacePattern(c, verbs, tail)
}

func splitUsageVerbs(rem string, colonJoined bool) (verbs []string, tail string) {
	rem = strings.TrimSpace(rem)
	if rem == "" {
		return nil, ""
	}
	fields := strings.Fields(rem)
	if colonJoined {
		if isUsageTail(fields[0]) {
			return nil, rem
		}
		return strings.Split(fields[0], ":"), strings.Join(fields[1:], " ")
	}
	i := 0
	for i < len(fields) && !isUsageTail(fields[i]) {
		i++
	}
	return fields[:i], strings.Join(fields[i:], " ")
}

func isUsageTail(tok string) bool {
	return tok == "--" || strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "<") || strings.HasPrefix(tok, "[")
}

func colonPattern(c *CLI, verbs []string, tail string) string {
	command := c.Command
	suffix := strings.Join(verbs, ":")
	if len(verbs) > 0 {
		for _, a := range c.Actions {
			if sameStrings(strings.Fields(a.Name), verbs) {
				suffix = strings.TrimPrefix(ColonName(command, a.Name), command+":")
				break
			}
		}
	}
	s := "flynn " + command
	if suffix != "" {
		s += ":" + suffix
	}
	if tail != "" {
		s += " " + tail
	}
	return s
}

func spacePattern(c *CLI, verbs []string, tail string) string {
	command := c.Command
	spaceVerbs := verbs
	colon := command + ":" + strings.Join(verbs, ":")
	for _, a := range c.Actions {
		if ColonName(command, a.Name) == colon || ColonName(command, a.Name) == command+":"+strings.Join(verbs, "-") {
			spaceVerbs = strings.Fields(a.Name)
			break
		}
	}
	s := "flynn " + command
	if len(spaceVerbs) > 0 {
		s += " " + strings.Join(spaceVerbs, " ")
	}
	if tail != "" {
		s += " " + tail
	}
	return s
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// DocoptUsageFor is DocoptUsage for the plugin verb in args (space form,
// as runPluginCommand passes it: ["set", "--auto-deploy=off"]).
//
// docopt cannot parse a doc that declares one long option twice, once as a
// flag and once with a value (github:connect --auto-deploy and
// github:set --auto-deploy=<on|off>): every parse then fails with "is not a
// unique prefix". When the doc has such a pair, DocoptUsageFor keeps only the
// usage lines of the verb in args and the option declaration whose form those
// lines use. A doc without such a pair is returned unchanged.
func (c *CLI) DocoptUsageFor(args []string) string {
	full := c.DocoptUsage()
	usage, rest, ok := cutUsageBlock(full)
	if !ok {
		return full
	}
	conflicts := conflictingOptions(rest)
	if len(conflicts) == 0 {
		return full
	}
	selected := verbPatterns(c, usagePatterns(usage), args)
	if len(selected) == 0 {
		return full
	}
	takesArg := map[string]bool{}
	for name := range conflicts {
		v, found := patternOptionTakesArg(selected, name)
		if !found {
			// Not used by this verb: keep the first declaration so docopt
			// reports an ordinary usage error.
			v = conflicts[name]
		}
		takesArg[name] = v
	}
	var b strings.Builder
	for i, p := range selected {
		if i == 0 {
			b.WriteString("usage: ")
		} else {
			b.WriteString("       ")
		}
		b.WriteString(p)
		b.WriteByte('\n')
	}
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		if keepOptionLine(line, takesArg) {
			b.WriteString(line)
			if i < len(lines)-1 {
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// optionDecl is one Options-section line: its long and short names and
// whether the option takes a value.
func optionDecl(line string) (names []string, takesArg, ok bool) {
	trim := strings.TrimSpace(line)
	if !strings.HasPrefix(trim, "-") {
		return nil, false, false
	}
	decl := trim
	if i := strings.Index(trim, "  "); i >= 0 {
		decl = trim[:i]
	}
	for _, tok := range strings.FieldsFunc(decl, func(r rune) bool { return r == ' ' || r == ',' }) {
		switch {
		case strings.HasPrefix(tok, "<"):
			takesArg = true
		case strings.HasPrefix(tok, "-"):
			name := tok
			if j := strings.IndexByte(tok, '='); j >= 0 {
				name = tok[:j]
				takesArg = true
			}
			names = append(names, name)
		}
	}
	return names, takesArg, len(names) > 0
}

// conflictingOptions maps each long option declared both as a flag and with
// a value to the form of its first declaration.
func conflictingOptions(rest string) map[string]bool {
	first := map[string]bool{}
	seen := map[string]map[bool]bool{}
	for _, line := range strings.Split(rest, "\n") {
		names, arg, ok := optionDecl(line)
		if !ok {
			continue
		}
		for _, n := range names {
			if !strings.HasPrefix(n, "--") {
				continue
			}
			if seen[n] == nil {
				seen[n] = map[bool]bool{}
				first[n] = arg
			}
			seen[n][arg] = true
		}
	}
	out := map[string]bool{}
	for n, forms := range seen {
		if forms[true] && forms[false] {
			out[n] = first[n]
		}
	}
	return out
}

func keepOptionLine(line string, takesArg map[string]bool) bool {
	names, arg, ok := optionDecl(line)
	if !ok {
		return true
	}
	for _, n := range names {
		if want, conflict := takesArg[n]; conflict && want != arg {
			return false
		}
	}
	return true
}

// verbPatterns returns the usage patterns (colon and space form) whose verb
// is the longest prefix of args; the bare command pattern when none is.
func verbPatterns(c *CLI, patterns, args []string) []string {
	prefix := "flynn " + c.Command
	type entry struct {
		pattern string
		verbs   []string
	}
	var entries []entry
	best := -1
	for _, p := range patterns {
		_, sf := usageForms(c, p)
		var verbs []string
		switch {
		case sf == prefix:
		case strings.HasPrefix(sf, prefix+" "):
			verbs, _ = splitUsageVerbs(strings.TrimPrefix(sf, prefix+" "), false)
		default:
			continue
		}
		if len(verbs) > len(args) || !sameStrings(verbs, args[:len(verbs)]) {
			continue
		}
		entries = append(entries, entry{p, verbs})
		if len(verbs) > best {
			best = len(verbs)
		}
	}
	var out []string
	for _, e := range entries {
		if len(e.verbs) == best {
			out = append(out, e.pattern)
		}
	}
	return out
}

// patternOptionTakesArg reports how the patterns spell a long option:
// --name=<v> or --name <v> takes a value, a bare --name is a flag.
func patternOptionTakesArg(patterns []string, name string) (takesArg, found bool) {
	for _, p := range patterns {
		for rem := p; ; {
			i := strings.Index(rem, name)
			if i < 0 {
				break
			}
			after := rem[i+len(name):]
			rem = after
			if i > 0 && !strings.ContainsRune(" [(|", rune(p[len(p)-len(after)-len(name)-1])) {
				continue
			}
			switch {
			case strings.HasPrefix(after, "="), strings.HasPrefix(strings.TrimLeft(after, " "), "<"):
				return true, true
			case after == "" || strings.ContainsRune(" ])|.", rune(after[0])):
				return false, true
			}
		}
	}
	return false, false
}
