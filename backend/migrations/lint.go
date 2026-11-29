package migrations

import (
	"fmt"
	"regexp"
	"strings"
)

// Lint reports statements in one migration file that are not expand/contract safe, that is, that could
// break the previous release still running against the new schema (a rolling deploy) or destroy data.
// A statement is allowed when a "-- destructive-ok: <reason>" comment sits on its own line or the line
// before: the reason is the review record. Dropping a constraint or trigger is allowed without a comment when
// the same file, or a migration passed in later, adds one of the same name (a redefinition, not a removal).
func Lint(name, sql string, later ...string) []string {
	var out []string
	lines := strings.Split(sql, "\n")
	ok := make([]bool, len(lines)+1) // ok[i]: line i is covered by a destructive-ok comment (own line or the one above)
	for i, l := range lines {
		if strings.Contains(l, "destructive-ok:") {
			ok[i], ok[i+1] = true, true
		}
	}
	body := dollarBodies.ReplaceAllString(sql, "$$$$")
	// walk statements, tracking the line each starts on
	line := 1
	for _, stmt := range strings.Split(body, ";") {
		start := line + leadingNewlines(stmt)
		line += strings.Count(stmt, "\n")
		clean := strings.TrimSpace(stripComments(stmt))
		if clean == "" {
			continue
		}
		covered := ok[start-1] || ok[start]
		up := strings.ToUpper(clean)
		for _, r := range rules {
			if !r.re.MatchString(up) || (r.also != nil && !r.also(up)) {
				continue
			}
			if r.redefine != nil && redefined(sql+"\n"+strings.Join(later, "\n"), r.redefine, clean) {
				continue
			}
			if covered {
				continue
			}
			out = append(out, fmt.Sprintf("%s:%d: %s: %.80s", name, start, r.why, oneLine(clean)))
		}
	}
	return out
}

var dollarBodies = regexp.MustCompile(`(?s)\$\$.*?\$\$`)

type rule struct {
	re       *regexp.Regexp
	also     func(upper string) bool // extra condition beyond the regexp, if any
	why      string
	redefine *regexp.Regexp // if set, a statement is fine when the same file re-adds what it drops
}

var (
	reNotNull    = regexp.MustCompile(`\bNOT\s+NULL\b`)
	reDefault    = regexp.MustCompile(`\bDEFAULT\b`)
	noDefaultAdd = func(up string) bool { return reNotNull.MatchString(up) && !reDefault.MatchString(up) }
	dropName     = regexp.MustCompile(`(?i)\bDROP\s+(?:CONSTRAINT|TRIGGER)\s+(?:IF\s+EXISTS\s+)?("?\w+"?)`)
)

var rules = []rule{
	{re: regexp.MustCompile(`\bDROP\s+(TABLE|COLUMN|SCHEMA|DATABASE|INDEX|TYPE|VIEW|EXTENSION)\b`), why: "drops data or an object the running release may use"},
	{re: regexp.MustCompile(`\bTRUNCATE\b`), why: "deletes every row"},
	{re: regexp.MustCompile(`\bDELETE\s+FROM\b`), why: "deletes rows"},
	{re: regexp.MustCompile(`\bRENAME\b`), why: "renaming breaks the running release; add the new name, migrate, then drop the old in a later release"},
	{re: regexp.MustCompile(`\bALTER\s+COLUMN\b.*\bTYPE\b`), why: "changes a column type (rewrites the table, breaks writers)"},
	{re: regexp.MustCompile(`\bSET\s+NOT\s+NULL\b`), why: "tightening to NOT NULL breaks the running release's inserts"},
	{re: regexp.MustCompile(`\bADD\s+COLUMN\b`), also: noDefaultAdd, why: "a NOT NULL column without a DEFAULT breaks the running release's inserts"},
	{re: regexp.MustCompile(`\bDROP\s+CONSTRAINT\b`), why: "removes a constraint", redefine: regexp.MustCompile(`(?i)(\bADD\s+CONSTRAINT\s+NAME\b|soko_add_check\(\s*'\w+'\s*,\s*'NAME')`)},
	{re: regexp.MustCompile(`\bDROP\s+TRIGGER\b`), why: "removes a trigger", redefine: regexp.MustCompile(`(?i)\bCREATE\s+TRIGGER\s+NAME\b`)},
}

func redefined(file string, pattern *regexp.Regexp, stmt string) bool {
	m := dropName.FindStringSubmatch(stmt)
	if m == nil {
		return false
	}
	name := regexp.QuoteMeta(strings.Trim(m[1], `"`))
	return regexp.MustCompile(strings.ReplaceAll(pattern.String(), "NAME", name)).MatchString(file)
}

func stripComments(s string) string {
	var b strings.Builder
	for _, l := range strings.Split(s, "\n") {
		if i := strings.Index(l, "--"); i >= 0 {
			l = l[:i]
		}
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

func leadingNewlines(s string) int {
	n := 0
	for _, r := range s {
		if r == '\n' {
			n++
		} else if r != ' ' && r != '\t' && r != '\r' {
			break
		}
	}
	return n
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
