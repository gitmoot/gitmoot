package cli

import (
	"path"
	"regexp"
	"strings"
	"unicode"
)

// The review level judge (JEV) is an outside model, so secret values are
// masked before a title or patch is sent. Only literals and unquoted config
// values are hidden: calls, names and operators stay readable, because a
// changed check on a token is exactly what the judge must see.

const judgeRedacted = "[REDACTED]"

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
)

type judgeTextKind int

const (
	judgeProse  judgeTextKind = iota // a value ends at the next space
	judgeConfig                      // a value runs to the end of the line
	judgeCode                        // an unquoted value may be a name or a call
)

func judgeKindOf(file string) judgeTextKind {
	switch strings.ToLower(path.Ext(file)) {
	case ".go", ".rs", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".swift", ".kt", ".java", ".c", ".h", ".cc", ".cpp", ".hpp", ".cs",
		".css", ".scss", ".html", ".vue", ".svelte", ".dart", ".rb", ".php", ".lean", ".sol", ".sql":
		return judgeCode
	case ".md", ".mdx", ".txt", ".rst":
		return judgeProse
	}
	return judgeConfig
}

// maskTitleForJudge masks the secrets of a pull request title.
func maskTitleForJudge(title string) string { return maskJudgeLine(title, judgeProse) }

// maskPatchForJudge masks the secrets of one file's patch line by line, so the
// "+" or "-" that starts each line is kept.
func maskPatchForJudge(file, patch string) string {
	kind := judgeKindOf(file)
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
				head += judgeRedacted
			} else {
				head += rest
			}
			lines[i] = marker + head
			continue
		}
		raw := strings.TrimSuffix(strings.Trim(body, " \t\r\"'`,;+"), `\n`)
		if judgeBase64Line.MatchString(raw) && (inKey || len(raw) >= 40) {
			lines[i] = marker + judgeRedacted
			continue
		}
		inKey = false
		lines[i] = marker + maskJudgeLine(body, kind)
	}
	return strings.Join(lines, "\n")
}

func maskJudgeLine(line string, kind judgeTextKind) string {
	line = judgeKeyFormats.ReplaceAllString(line, judgeRedacted)
	line = judgeURLLogin.ReplaceAllString(line, "${1}"+judgeRedacted+"@")
	line = replaceJudgeGroups(judgeAuthHeader, line, func(m []string) string {
		if strings.ContainsFunc(m[3], unicode.IsDigit) || len(m[3]) >= 20 {
			return m[1] + m[2] + judgeRedacted
		}
		return m[0]
	})
	line = judgeOpaqueRun.ReplaceAllStringFunc(line, func(run string) string {
		if opaqueJudgeRun(run) {
			return judgeRedacted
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
	line = maskJudgeLiterals(line)
	line = judgeFlag.ReplaceAllString(line, "${1}"+judgeRedacted)
	return maskJudgeAssignments(line, kind)
}

// maskJudgeLiterals hides every quoted literal that follows a secret name. A
// literal that is itself a key of an object ({"token": …) stays.
func maskJudgeLiterals(line string) string {
	first := judgeSecretName.FindStringIndex(line)[0]
	var out strings.Builder
	written := 0
	for i := 0; i < len(line); i++ {
		quote := line[i]
		if quote == '\\' {
			i++
			continue
		}
		if quote != '"' && quote != '\'' && quote != '`' || quote == '\'' && i > 0 && isJudgeWordByte(line[i-1]) {
			continue
		}
		end := i + 1
		for end < len(line) && line[end] != quote {
			if line[end] == '\\' && quote != '`' {
				end++
			}
			end++
		}
		end = min(end, len(line))
		content := line[i+1 : end]
		masked := content
		switch {
		case strings.TrimSpace(content) == "" || content == judgeRedacted:
		case first < i && !judgeObjectKey(line, i, end):
			masked = judgeRedacted
		default:
			masked = maskJudgeAssignments(content, judgeProse)
		}
		out.WriteString(line[written : i+1])
		out.WriteString(masked)
		written = end
		i = end
	}
	out.WriteString(line[written:])
	return out.String()
}

func judgeObjectKey(line string, start, end int) bool {
	before := strings.TrimSpace(line[:start])
	after := ""
	if end < len(line) {
		after = strings.TrimSpace(line[end+1:])
	}
	return strings.HasPrefix(after, ":") && (before == "" || strings.HasSuffix(before, "{") || strings.HasSuffix(before, ","))
}

// maskJudgeAssignments hides unquoted values assigned to a secret name.
func maskJudgeAssignments(text string, kind judgeTextKind) string {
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
			out.WriteString(judgeRedacted)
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
