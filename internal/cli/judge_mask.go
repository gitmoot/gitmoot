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

const judgeRedacted = "[REDACTED"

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

const judgeSecretWord = `(?:pass(?:w|phrase|code)|(?:\b|_)pass\b|pwd|secret|token|credential|bearer|(?:api|private|access|signing|encryption|auth|service|client)[_-]?key|\bauth(?:orization)?\b)`

var (
	// judgeKeyFormats are keys known by their shape, wherever they stand.
	judgeKeyFormats = regexp.MustCompile(`(?i)github_pat_\w{16,}|\bgh[opsur]_\w{16,}|\bglpat-[\w-]{16,}|\b[srp]k[-_][\w-]{16,}|\bwhsec_\w{16,}|\bxox[a-z]-[\w-]{10,}|\bA[KS]IA[A-Z0-9]{12,}|\bAIza[\w-]{20,}|\beyJ[\w-]+\.[\w.-]+`)
	judgeURLLogin   = regexp.MustCompile("(://[^\\s/@:\"'`]*:)[^\\s@\"'`]+@")
	judgeAuthHeader = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)([\w.~+/=-]{8,})`)
	judgeOpaqueRun  = regexp.MustCompile(`[\w+=-]{32,}`)
	judgeBase64Line = regexp.MustCompile(`^[A-Za-z0-9+/=]{16,}$`)

	judgeSecretName = regexp.MustCompile(`(?i)` + judgeSecretWord)
	// judgeAssignment is a secret name, an operator and an unquoted value.
	judgeAssignment = regexp.MustCompile("(?i)(" + judgeSecretWord + "[\\w.-]*[\"'`]?\\]?\\s*(?::=|=>|===?|=|:)\\s*)([^\\s\"'`].*)$")
	judgeFlag       = regexp.MustCompile("(?i)(--?[\\w-]*" + judgeSecretWord + "[\\w-]*\\s+)([^\\s\"'`-][^\\s\"'`]*)")
	judgeCountName  = regexp.MustCompile(`(?i)token`)
	judgeNumber     = regexp.MustCompile(`^\d[\d_.]*[,;)]*$`)
	judgeFirstWord  = regexp.MustCompile(`^\S+`)
	// judgeSettingWord is a switch, not a secret: the judge must read it.
	judgeSettingWord = regexp.MustCompile(`(?i)^(?:true|false|none|null|nil|undefined|required|optional|enabled|disabled|yes|no|on|off)[,;)}\]]*$`)
	// judgeVariable is a literal that only names a shell or workflow variable.
	judgeVariable = regexp.MustCompile(`^(?:\$[A-Z_][A-Z0-9_]*|\$\{[A-Z_][A-Z0-9_]*\}|\$\{\{[^{}]*\}\})$`)
	judgeAuthName = regexp.MustCompile(`(?i)^auth(?:orization)?\W*$`)
	judgeLowWord  = regexp.MustCompile(`^[a-z]+[,;.]?$`)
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
	line = judgeOpaqueRun.ReplaceAllStringFunc(line, func(run string) string {
		if opaqueJudgeRun(run) {
			return m.hide(run)
		}
		return run
	})
	if !judgeSecretName.MatchString(line) {
		return line
	}
	if kind == judgeCode {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "/*") {
			kind = judgeProse
		}
	}
	line = m.literals(line, kind)
	line = replaceJudgeGroups(judgeFlag, line, func(g []string) string {
		if strings.HasPrefix(g[2], "$") || strings.HasPrefix(g[2], judgeRedacted) {
			return g[0]
		}
		return g[1] + m.hide(g[2])
	})
	return m.assignments(line, kind)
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
		if quote != '"' && quote != '\'' && quote != '`' || quote == '\'' && start > 0 && isJudgeWordByte(line[start-1]) {
			continue
		}
		open := line[start : i+1]
		end := i + 1
		if escaped {
			if next := strings.Index(line[end:], open); next >= 0 {
				end += next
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
		case kind != judgeCode && judgeVariable.MatchString(content):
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
			hidden = strings.TrimRight(value, " \t\r")
		}
		if keepJudgeValue(name, word, kind) {
			out.WriteString(word)
			hidden = word
		} else {
			out.WriteString(m.hide(hidden))
		}
		text = value[len(hidden):]
	}
}

func keepJudgeValue(name, word string, kind judgeTextKind) bool {
	switch {
	case strings.HasPrefix(word, judgeRedacted), strings.HasPrefix(word, "$"), strings.ContainsRune("{[(<|&", rune(word[0])):
		return true // already masked, a reference, or structure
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
