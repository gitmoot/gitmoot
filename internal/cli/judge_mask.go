package cli

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
)

// The review level judge (JEV) is an outside model, so secret values are
// masked before a title or patch is sent. Only literals and unquoted config
// values are hidden: calls, names and operators stay readable, because a
// changed check on a token is exactly what the judge must see.

const (
	judgeRedacted = "[REDACTED"
	// judgeLongLine is a minified or generated line. With a secret name in it,
	// it is hidden whole: masking it value by value costs more than it shows.
	judgeLongLine = 4096
)

// judgeMask numbers the values it hides, the same value with the same number:
// a "-" and a "+" line that differ only in a hidden value must still differ for
// the judge.
type judgeMask struct{ numbers map[string]int }

func newJudgeMask() judgeMask { return judgeMask{numbers: map[string]int{}} }

func (m judgeMask) hide(value string) string {
	if judgeSettingWord.MatchString(value) {
		return value
	}
	number, ok := m.numbers[value]
	if !ok {
		number = len(m.numbers) + 1
		m.numbers[value] = number
	}
	return fmt.Sprintf("%s-%d]", judgeRedacted, number)
}

const judgeSecretWord = `(?:pass(?:w|phrase|code)|(?:\b|_)pass\b|(?-i:[a-z]Pass)\b|pwd|secret|token|credential|bearer|(?:api|private|access|signing|encryption|auth|service|client)[_-]?key|\bauth(?:orization)?\b)`

var (
	// judgeKeyFormats are keys known by their shape, wherever they stand.
	judgeKeyFormats = regexp.MustCompile(`(?i)github_pat_\w{16,}|\bgh[opsur]_\w{16,}|\bglpat-[\w-]{16,}|\b[srp]k[-_][\w-]{16,}|\bwhsec_\w{16,}|\bxox[a-z]-[\w-]{10,}|\bA[KS]IA[A-Z0-9]{12,}|\bAIza[\w-]{20,}|\beyJ[\w-]+\.[\w.-]+`)
	judgeURLLogin   = regexp.MustCompile("(://[^\\s/@:\"'`]*:)[^\\s@\"'`]+@")
	judgeAuthHeader = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)([\w.~+/=-]{8,})`)
	judgeOpaqueRun  = regexp.MustCompile(`[\w+=-]{32,}`)
	judgeBase64Line = regexp.MustCompile(`^[A-Za-z0-9+/]{16,}={0,2}$`)

	judgeSecretName = regexp.MustCompile(`(?i)` + judgeSecretWord)
	// judgeAssignment is a secret name, an operator and an unquoted value.
	judgeAssignment = regexp.MustCompile("(?i)(" + judgeSecretWord + "[\\w.-]*[\"'`]?\\]?\\s*(?::=|=>|===?|=|:)\\s*)([^\\s\"'`].*)$")
	judgeFlag       = regexp.MustCompile("(?i)(--?[\\w-]*" + judgeSecretWord + "[\\w-]*\\s+)([^\\s\"'`-][^\\s\"'`]*)")
	judgeCountName  = regexp.MustCompile(`(?i)token`)
	judgeNumber     = regexp.MustCompile(`^\d[\d_.]*[,;)]*$`)
	judgeFirstWord  = regexp.MustCompile(`^\S+`)
	// judgeSettingWord is a switch, not a secret: the judge must read it.
	judgeSettingWord = regexp.MustCompile(`(?i)^(?:true|false|none|null|nil|undefined|required|optional|enabled|disabled|yes|no|on|off)[,;)}\]]*$`)
	// judgeVariable is a value that only names a shell or workflow variable. A
	// default in it (${NAME:-value}) is a value again.
	judgeVariable = regexp.MustCompile("^(?:\\$[\\w@*#?]+|\\$\\{\\w+\\}|\\$\\{\\{[^{}]*\\}\\}|\\$\\(.*)[,;)\\]}\"'`]*$")
	judgeHidden   = regexp.MustCompile(`^\[REDACTED-\d+\]\W*$`)
	// judgeMixedRun finds what the forms above miss beside a secret name, in a
	// comment, an XML element or half a key: a word of letters and digits.
	judgeMixedRun = regexp.MustCompile(`\[REDACTED-\d+\]|[\w+=!@#%^*~?]{8,}`)
	judgeTypeName = regexp.MustCompile(`(?i)(?:sha|base|utf|int|float|hmac|aes|rsa|oauth|ed|http|ipv|line|test|v)_?\d`)
	judgeAuthName = regexp.MustCompile(`(?i)^auth(?:orization)?\W*$`)
	judgeLowWord  = regexp.MustCompile(`^[a-z]+[,;.]?$`)

	// judgeFlowToken splits a one-line YAML or JSON object or list.
	judgeFlowToken = regexp.MustCompile(`\[REDACTED-\d+\]|\$\{\{[^{}]*\}\}|\$\{\w+\}|"(?:\\.|[^"\\])*"|'[^']*'|[{}\[\],]|\s+|[^\s{}\[\],"'](?:[^{}\[\],"']*[^\s{}\[\],"'])?|.`)
	judgeFlowKey   = regexp.MustCompile(`^([\w.-]*)\s*:(?:\s+|$)`)
	judgeFlowEnd   = regexp.MustCompile(`^\s*(?:$|[,}\]#])`)
	judgeEnvName   = regexp.MustCompile(`^[A-Z]+(?:_[A-Z0-9]+)*$`)
)

type judgeTextKind int

const (
	judgeProse  judgeTextKind = iota // a value ends at the next space
	judgeConfig                      // a value runs to the end of the line
	judgeCode                        // an unquoted value may be a name or a call
	judgeShell                       // like prose, and "$NAME" is a reference
)

func judgeKindOf(file string) judgeTextKind {
	switch strings.ToLower(path.Ext(file)) {
	case ".go", ".rs", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".py", ".swift", ".kt", ".kts", ".java", ".scala", ".groovy", ".gradle",
		".c", ".h", ".cc", ".cpp", ".hpp", ".m", ".mm", ".cs", ".fs", ".css", ".scss", ".html", ".vue", ".svelte", ".astro", ".dart", ".rb", ".php", ".pl",
		".lua", ".zig", ".nim", ".ex", ".exs", ".erl", ".hs", ".ml", ".clj", ".jl", ".r", ".lean", ".sol", ".sql", ".proto", ".tf", ".tfvars", ".hcl":
		return judgeCode
	case ".sh", ".bash", ".zsh", ".fish":
		return judgeShell
	case ".md", ".mdx", ".txt", ".rst":
		return judgeProse
	}
	return judgeConfig
}

// maskTitleForJudge masks the secrets of a pull request title.
func maskTitleForJudge(title string) string { return newJudgeMask().line(title, judgeProse) }

// maskPatchForJudge masks the secrets of one file's patch line by line, so the
// "+" or "-" that starts each line is kept.
func maskPatchForJudge(file, patch string) string {
	kind, mask := judgeKindOf(file), newJudgeMask()
	lines := strings.Split(patch, "\n")
	inKey := false
	for i, line := range lines {
		marker, body := "", line
		if body != "" && strings.ContainsRune("+- ", rune(body[0])) {
			marker, body = body[:1], body[1:]
		}
		if at := strings.Index(body, "PRIVATE KEY-----"); at >= 0 && strings.Contains(body[:at], "-----BEGIN") {
			inKey = true
			head := body[:at+len("PRIVATE KEY-----")]
			if rest := body[len(head):]; strings.ContainsFunc(rest, unicode.IsLetter) {
				head += mask.hide(rest)
			} else {
				head += rest
			}
			lines[i] = marker + head
			continue
		}
		raw := strings.TrimSuffix(strings.Trim(body, " \t\r\"'`,;+"), `\n`)
		if judgeBase64Line.MatchString(raw) && (inKey || len(raw) >= 40) {
			lines[i] = marker + mask.hide(raw)
			continue
		}
		inKey = false
		lines[i] = marker + mask.line(body, kind)
	}
	return strings.Join(lines, "\n")
}

func (m judgeMask) line(line string, kind judgeTextKind) string {
	secret := judgeSecretName.MatchString(line)
	line = judgeKeyFormats.ReplaceAllStringFunc(line, m.hide)
	line = replaceJudgeGroups(judgeURLLogin, line, func(g []string) string {
		return g[1] + m.hide(g[0][len(g[1]):]) + "@"
	})
	line = replaceJudgeGroups(judgeAuthHeader, line, func(g []string) string {
		if strings.ContainsFunc(g[3], unicode.IsDigit) || len(g[3]) >= 20 {
			return g[1] + g[2] + m.hide(g[3])
		}
		return g[0]
	})
	if secret {
		if len(line) > judgeLongLine {
			return m.hide(line)
		}
		line = m.besideSecretName(line, kind)
	}
	// Last, because a run can hold "NAME=" and the first part of its value.
	return judgeOpaqueRun.ReplaceAllStringFunc(line, func(run string) string {
		if opaqueJudgeRun(run) {
			return m.hide(run)
		}
		return run
	})
}

func (m judgeMask) besideSecretName(line string, kind judgeTextKind) string {
	if kind == judgeCode {
		trimmed := strings.TrimSpace(line)
		for _, marker := range []string{"//", "#", "*", "/*", "--"} {
			if strings.HasPrefix(trimmed, marker) {
				kind = judgeProse
			}
		}
	}
	line = m.literals(line, kind)
	line = replaceJudgeGroups(judgeFlag, line, func(g []string) string {
		if strings.HasPrefix(g[2], "$") || strings.HasPrefix(g[2], judgeRedacted) {
			return g[0]
		}
		return g[1] + m.hide(g[2])
	})
	comment := ""
	if kind == judgeCode {
		at := judgeCommentStart(line)
		line, comment = line[:at], line[at:]
	}
	return m.mixedRuns(m.assignments(line, kind), kind) + m.mixedRuns(m.assignments(comment, judgeProse), judgeProse)
}

// judgeCommentStart finds the comment behind the code of a line, or its end.
func judgeCommentStart(line string) int {
	for i := 0; i < len(line); i++ {
		rest := line[i:]
		spaced := i > 0 && (line[i-1] == ' ' || line[i-1] == '\t')
		switch quote := line[i]; {
		case quote == '"' || quote == '`' || quote == '\'' && judgeStringPrefix(line, i):
			end := i + 1
			for end < len(line) && line[end] != quote {
				if line[end] == '\\' && quote != '`' {
					end++
				}
				end++
			}
			if end < len(line) {
				i = end
			}
		case strings.HasPrefix(rest, "/*"),
			strings.HasPrefix(rest, "//") && (i == 0 || line[i-1] != ':'),
			spaced && (strings.HasPrefix(rest, "# ") || strings.HasPrefix(rest, "-- ")):
			return i
		}
	}
	return len(line)
}

// mixedRuns hides the words of letters and digits that are left on a line with a
// secret name. Names stay: a call, a type, or a name that says "token" itself.
func (m judgeMask) mixedRuns(line string, kind judgeTextKind) string {
	var out strings.Builder
	written := 0
	for _, at := range judgeMixedRun.FindAllStringIndex(line, -1) {
		run := line[at[0]:at[1]]
		if run[0] == '[' || !strings.ContainsFunc(run, unicode.IsDigit) || !strings.ContainsFunc(run, unicode.IsLetter) || judgeSecretName.MatchString(run) {
			continue
		}
		call := at[1] < len(line) && line[at[1]] == '('
		if kind == judgeCode && (call || strings.Contains(run, "_") || judgeTypeName.MatchString(run)) {
			continue
		}
		out.WriteString(line[written:at[0]])
		out.WriteString(m.hide(run))
		written = at[1]
	}
	out.WriteString(line[written:])
	return out.String()
}

// judgeStringPrefix reports whether the quote at i opens a prefixed literal such
// as Python's b'...'; after any other word byte it is an apostrophe.
func judgeStringPrefix(line string, i int) bool {
	start := i
	for start > 0 && isJudgeWordByte(line[start-1]) {
		start--
	}
	prefix := strings.ToLower(line[start:i])
	return len(prefix) <= 2 && strings.Trim(prefix, "bruf") == ""
}

// literals hides every quoted literal that follows a secret name. A literal
// that is itself a key of an object ({"token": …) stays, and one that holds a
// secret name of its own, such as JSON in a string, is masked inside. An escaped
// quote opens a literal too: that is how JSON stands in a quoted string.
func (m judgeMask) literals(line string, kind judgeTextKind) string {
	name := judgeSecretName.FindStringIndex(line)
	if name == nil {
		return line
	}
	var out strings.Builder
	written := 0
	for i := 0; i < len(line); i++ {
		start := i
		escaped := line[i] == '\\'
		if escaped {
			i++
			if i == len(line) {
				break
			}
		}
		quote := line[i]
		if quote != '"' && quote != '\'' && quote != '`' || quote == '\'' && !judgeStringPrefix(line, start) {
			continue
		}
		open := line[start : i+1]
		end := i + 1
		if escaped {
			if next := strings.Index(line[end:], open); next >= 0 {
				end += next
			} else if kind == judgeCode {
				continue // an escape in a pattern, not the start of a literal
			} else {
				end = len(line)
			}
		} else {
			for end < len(line) && line[end] != quote {
				if line[end] == '\\' && quote != '`' {
					end++
				}
				end++
			}
			end = min(end, len(line))
		}
		content := line[i+1 : end]
		masked := content
		switch {
		case strings.TrimSpace(content) == "" || strings.HasPrefix(content, judgeRedacted) && strings.Index(content, "]") == len(content)-1:
		case kind != judgeCode && judgeVariable.MatchString(content) && (quote != '\'' || strings.HasPrefix(content, "${{")):
			// a reference; in single quotes "$" is a plain character
		case name[0] < start && !judgeObjectKey(line[:start], line[min(end+len(open), len(line)):]):
			masked = m.hide(content)
		default:
			masked = m.assignments(m.literals(content, judgeProse), judgeProse)
		}
		out.WriteString(line[written : i+1])
		out.WriteString(masked)
		written = end
		i = end + len(open) - 1
	}
	out.WriteString(line[written:])
	return out.String()
}

func judgeObjectKey(before, after string) bool {
	before, after = strings.TrimSpace(before), strings.TrimSpace(after)
	return strings.HasPrefix(after, ":") && (before == "" || strings.HasSuffix(before, "{") || strings.HasSuffix(before, ","))
}

// assignments hides unquoted values assigned to a secret name.
func (m judgeMask) assignments(text string, kind judgeTextKind) string {
	var out strings.Builder
	for {
		at := judgeAssignment.FindStringSubmatchIndex(text)
		if at == nil {
			out.WriteString(text)
			return out.String()
		}
		out.WriteString(text[:at[4]])
		name, value := text[at[2]:at[3]], text[at[4]:]
		word := judgeFirstWord.FindString(value)
		hidden := word
		if kind == judgeConfig {
			if masked, size := m.flow(name, value); size > 0 {
				out.WriteString(masked)
				text = value[size:]
				continue
			}
			hidden = strings.TrimRight(value, " \t\r")
		}
		if keepJudgeValue(name, word, hidden, kind) {
			out.WriteString(word)
			hidden = word
		} else {
			out.WriteString(m.hide(hidden))
		}
		text = value[len(hidden):]
	}
}

// flow masks inside a one-line object or list under a secret name, so that its
// keys and switches stay readable. It returns the size of the text it handled,
// or 0 when value is no closed object or list.
func (m judgeMask) flow(name, value string) (string, int) {
	if value[0] != '{' && value[0] != '[' {
		return "", 0
	}
	var out strings.Builder
	var outer []string // the name that holds at each open level
	for _, at := range judgeFlowToken.FindAllStringIndex(value, -1) {
		token := value[at[0]:at[1]]
		switch {
		case judgeHidden.MatchString(token):
			if at[0] == 0 {
				return "", 0
			}
		case token == "{", token == "[":
			outer = append(outer, name)
		case token == "}", token == "]":
			name, outer = outer[len(outer)-1], outer[:len(outer)-1]
			if len(outer) == 0 {
				out.WriteString(token)
				if !judgeFlowEnd.MatchString(value[at[1]:]) {
					return "", 0
				}
				return out.String(), at[1]
			}
		case token == ",":
			name = outer[len(outer)-1]
		case strings.TrimSpace(token) == "", token[0] == '"', token[0] == '\'':
			if judgeSecretName.MatchString(token) && strings.HasPrefix(strings.TrimSpace(value[at[1]:]), ":") {
				name = strings.Trim(token, `"'`)
			}
		default:
			if key := judgeFlowKey.FindStringSubmatch(token); key != nil {
				if judgeSecretName.MatchString(key[1]) {
					name = key[1]
				}
				out.WriteString(key[0])
				token = token[len(key[0]):]
			}
			open := judgeAuthName.MatchString(name) && (judgeLowWord.MatchString(token) || judgeNumber.MatchString(token))
			if token != "" && !open && !judgeVariable.MatchString(token) && !judgeEnvName.MatchString(token) {
				token = m.hide(token)
			}
		}
		out.WriteString(token)
	}
	return "", 0
}

// keepJudgeValue decides on a value (what would be hidden) by its first word.
func keepJudgeValue(name, word, value string, kind judgeTextKind) bool {
	switch {
	case judgeHidden.MatchString(value), judgeVariable.MatchString(value):
		return true // already masked, or a reference
	case kind == judgeConfig && !strings.ContainsFunc(value, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }),
		kind != judgeConfig && !strings.HasPrefix(word, judgeRedacted) && strings.ContainsRune("{[(<|&", rune(word[0])):
		return true // structure
	case judgeNumber.MatchString(word) && judgeCountName.MatchString(name):
		return true // a token count or limit
	case kind == judgeProse && judgeAuthName.MatchString(name) && judgeLowWord.MatchString(word):
		return true // "fix auth: disable expiry check"
	case kind != judgeCode:
		return false
	}
	return !strings.ContainsFunc(word, unicode.IsDigit) || strings.ContainsAny(word, "(")
}

// opaqueJudgeRun tells random key text from a long name: letters and digits
// alternate often in the first, rarely in the second.
func opaqueJudgeRun(run string) bool {
	changes, last := 0, 0
	for _, r := range run {
		class := last
		switch {
		case unicode.IsDigit(r):
			class = 1
		case unicode.IsLetter(r):
			class = 2
		}
		if last != 0 && class != last {
			changes++
		}
		last = class
	}
	return changes >= 4
}

func isJudgeWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func replaceJudgeGroups(pattern *regexp.Regexp, text string, replace func([]string) string) string {
	return pattern.ReplaceAllStringFunc(text, func(match string) string {
		return replace(pattern.FindStringSubmatch(match))
	})
}
