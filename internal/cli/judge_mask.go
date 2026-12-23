package cli

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// The review level judge (JEV) is an outside model, so secret values and
// personal data are masked before a title or patch is sent. Personal data is
// known by its shape: Italian tax codes, mail addresses and mobile numbers. Of
// the lines with a secret name, only literals and unquoted config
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
type judgeMask struct {
	numbers  map[string]int
	ext      string
	kind     judgeTextKind
	comments []string // what opens a comment in a code file
	flows    bool     // a config file that may hold one-line objects and lists
}

func newJudgeMask(file string) judgeMask {
	mask := judgeMask{numbers: map[string]int{}, ext: strings.ToLower(path.Ext(file)), kind: judgeCode}
	switch mask.ext {
	case ".go", ".rs", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".swift", ".kt", ".kts", ".java", ".scala", ".groovy", ".gradle",
		".c", ".h", ".cc", ".cpp", ".hpp", ".mm", ".cs", ".css", ".scss", ".dart", ".zig", ".sol", ".proto":
		mask.comments = []string{"//", "/*"}
	case ".py", ".rb", ".pl", ".r", ".jl", ".nim", ".ex", ".exs":
		mask.comments = []string{"#"}
	case ".tf", ".tfvars", ".hcl":
		mask.comments = []string{"#", "//", "/*"}
	case ".php":
		mask.comments = []string{"#", "//", "/*", "<!--"}
	case ".html", ".vue", ".svelte", ".astro":
		mask.comments = []string{"<!--", "//", "/*"}
	case ".sql":
		mask.comments = []string{"--", "/*", "#"}
	case ".m": // Objective-C or MATLAB
		mask.comments = []string{"//", "/*", "%"}
	case ".fs":
		mask.comments = []string{"//", "(*"}
	case ".ml":
		mask.comments = []string{"(*"}
	case ".lua":
		mask.comments = []string{"--"}
	case ".hs":
		mask.comments = []string{"--", "{-"}
	case ".lean":
		mask.comments = []string{"--", "/-"}
	case ".erl":
		mask.comments = []string{"%"}
	case ".clj":
		mask.comments = []string{";"}
	case ".sh", ".bash", ".zsh", ".fish":
		mask.kind = judgeShell
	case ".md", ".mdx", ".txt", ".rst":
		mask.kind = judgeProse
	case ".yaml", ".yml", ".json", ".jsonc", ".json5", ".toml":
		mask.kind, mask.flows = judgeConfig, true
	default:
		mask.kind = judgeConfig
	}
	return mask
}

// judgeCommentEnds closes the comments that can end inside a line.
var judgeCommentEnds = map[string]string{"/*": "*/", "<!--": "-->", "(*": "*)", "{-": "-}", "/-": "-/"}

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

// judgeEntryEnd lacks the operator of the next entry's key and three brackets.
const judgeEntryEnd = `^(?:\s*[}\]][}\]\s]*,\s*[{\[]|[}\]\s]*(?:$|\s#|,\s*(?:$|"|[\w.-]+\s*`

const (
	// judgePhoneGap is what stands between two groups of a phone number: spaces,
	// also no-break ones, dashes, dots, slashes and brackets.
	judgePhoneGap = `[ \x{A0}\x{202F}./()\x{2010}-\x{2013}-]{0,3}`
	judgePhone    = `(?:(?:\+|00)?39` + judgePhoneGap + `)?3\d{2}(?:` + judgePhoneGap + `\d){6,7}|\+[1-9]\d{0,2}(?:` + judgePhoneGap + `\d){7,12}`
)

const judgeSecretWord = `(?:pass(?:w|phrase|code)|(?:\b|_)pass\b|(?-i:[a-z]Pass)\b|pwd|secret|token|credential|bearer|(?:api|private|access|signing|encryption|auth|service|client)[_-]?key|\bauth(?:orization)?\b)`

var (
	// judgeKeyFormats are keys known by their shape, wherever they stand.
	judgeKeyFormats = regexp.MustCompile(`(?i)github_pat_\w{16,}|\bgh[opsur]_\w{16,}|\bglpat-[\w-]{16,}|\b[srp]k[-_][\w-]{16,}|\bwhsec_\w{16,}|\bxox[a-z]-[\w-]{10,}|\b(?-i:A[KS]IA)[A-Z0-9]{12,}|\bAIza[\w-]{20,}|\beyJ[\w-]+\.[\w.-]+`)
	judgeURLLogin   = regexp.MustCompile("(://[^\\s/@:\"'`]*:)[^\\s@\"'`]+@")
	judgeAuthHeader = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)([\w.~+/=-]{8,})`)
	judgeOpaqueRun  = regexp.MustCompile(`[\w+=-]{32,}`)
	judgeBase64Line = regexp.MustCompile(`^[A-Za-z0-9+/]{16,}={0,2}$`)

	judgeMailAddress = regexp.MustCompile(`(?i)[\p{L}\p{N}_.+%-]+(?:@|%40)(?:[\p{L}\p{N}-]+\.)+\p{L}{2,}`)
	// judgePublicAddress is no person's address: a git remote, an example, a
	// label in Kotlin (this@Session.close) or an image size (logo@2x.png).
	judgePublicAddress = regexp.MustCompile(`(?i)^(?:git|this|super|return)@|@(?:[\w-]+\.)*example\.(?:com|org|net)$|@[1-4]x\.(?:png|jpe?g|webp|avif|gif|svg|ico)$`)
	// judgeTaxCode allows the letters that replace digits in codes that would
	// otherwise be the same.
	judgeTaxCode = regexp.MustCompile(`(?i)[A-Z]{6}[0-9LMNP-V]{2}[ABCDEHLMPRST][0-9LMNP-V]{2}[A-Z][0-9LMNP-V]{3}[A-Z]`)
	// judgePhoneNumber is an Italian mobile number, with or without its prefix,
	// or any number written with "+" and a country prefix, in any grouping.
	judgePhoneNumber = regexp.MustCompile(judgePhone)
	judgePhoneStart  = regexp.MustCompile(`^(?:` + judgePhone + `)`)

	judgeSecretName = regexp.MustCompile(`(?i)` + judgeSecretWord)
	// judgeAssignment is a secret name, an operator and the start of an unquoted
	// value.
	judgeAssignment = regexp.MustCompile("(?i)(" + judgeSecretWord + "[\\w.-]*[\"'`]?\\]?\\s*(?::=|=>|===?|=|:)\\s*)([^\\s\"'`])")
	judgeFlag       = regexp.MustCompile("(?i)(--?[\\w-]*" + judgeSecretWord + "[\\w-]*\\s+|--[\\w-]*" + judgeSecretWord + "[\\w-]*=)([^\\s\"'`=-][^\\s\"'`]*)")
	judgeCountName  = regexp.MustCompile(`(?i)token`)
	judgeNumber     = regexp.MustCompile(`^\d[\d_.]*[,;)]*$`)
	judgeFirstWord  = regexp.MustCompile(`^\S+`)
	// judgeSettingWord is a switch, not a secret: the judge must read it.
	judgeSettingWord = regexp.MustCompile(`(?i)^(?:true|false|none|null|nil|undefined|required|optional|enabled|disabled|yes|no|on|off)[,;)}\]]*$`)
	// judgeVariable is a value that only names a shell or workflow variable. A
	// default in it (${NAME:-value}) is a value again.
	judgeVariable  = regexp.MustCompile("^(?:\\$[\\w@*#?]+|\\$\\{\\w+\\}|\\$\\{\\{[^{}]*\\}\\}|\\$\\(.*)[,;)\\]}\"'`]*$")
	judgeLowerName = regexp.MustCompile(`^\$\w*[a-z]`)
	judgeHidden    = regexp.MustCompile(`^\[REDACTED-\d+\]\W*$`)
	// judgeMixedRun finds what the forms above miss beside a secret name, in a
	// comment, an XML element or half a key: a word of letters and digits.
	judgeMixedRun = regexp.MustCompile(`\[REDACTED-\d+\]|[\w+=!@#%^*~?]{8,}`)
	judgeTypeName = regexp.MustCompile(`(?i)(?:sha|base|utf|int|float|hmac|aes|rsa|oauth|ed|http|ipv|line|test|v)_?\d`)
	judgeAuthName = regexp.MustCompile(`(?i)^auth(?:orization)?\W*$`)
	judgeLowWord  = regexp.MustCompile(`^[a-z]+[,;.]?$`)

	// Tokens of a one-line YAML or JSON object or list: a value that is already
	// masked or only a reference, a quoted text, and an unquoted key or value.
	judgeFlowKept   = regexp.MustCompile(`^(?:\[REDACTED-\d+\]|\$\{\{[^{}]*\}\}|\$\{\w+\})`)
	judgeFlowQuoted = regexp.MustCompile(`^(?:"(?:\\.|[^"\\])*"|'[^']*')`)
	judgeFlowKey    = regexp.MustCompile(`^([\w.-]+)\s*:(?:\s|$)`)
	judgeTableKey   = regexp.MustCompile(`^([\w.-]+)\s*=`) // in TOML
	judgeFlowPlain  = regexp.MustCompile(`^[^{}\[\],"']+`)
	// What may follow a closed object or list: in a config file its end or the
	// next entry, elsewhere no word that sticks to it.
	judgeFlowEnd    = regexp.MustCompile(judgeEntryEnd + `:)))`)
	judgeTableEnd   = regexp.MustCompile(judgeEntryEnd + `=)))`) // in TOML
	judgeFlowEndAny = regexp.MustCompile(`^(?:[^\s\pL\pN]*(?:\s|$)|[}\]]*,\s*"|[}\]]+,\s*[{\[])`)
	judgeSticky     = regexp.MustCompile(`^\S*`)
	// judgeStarCode is a line of code that starts with a pointer, not with the
	// star of a block comment.
	judgeStarCode   = regexp.MustCompile(`^\*+[A-Za-z_][\w.>\[\]-]*\s*(?:[-+*/|&^:]?=|\+\+|--)`)
	judgeSecretList = regexp.MustCompile(`(?i)secrets["']?\s*[:=]?\s*$`)
	judgeEnvName    = regexp.MustCompile(`^[A-Z]+(?:_[A-Z0-9]+)*$`)
)

type judgeTextKind int

const (
	judgeProse  judgeTextKind = iota // a value ends at the next space
	judgeConfig                      // a value runs to the end of the line
	judgeCode                        // an unquoted value may be a name or a call
	judgeShell                       // like prose, and "$NAME" is a reference
)

// maskTitleForJudge masks the secrets of a pull request title.
func maskTitleForJudge(title string) string { return newJudgeMask("title.txt").line(title) }

// maskPathForJudge masks personal data in a file's path.
func maskPathForJudge(path string) string { return newJudgeMask("path.txt").personalData(path) }

// maskPatchForJudge masks the secrets of one file's patch line by line, so the
// "+" or "-" that starts each line is kept.
func maskPatchForJudge(file, patch string) string {
	mask := newJudgeMask(file)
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
		lines[i] = marker + mask.line(body)
	}
	return strings.Join(lines, "\n")
}

func (m judgeMask) line(line string) string {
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
		line = m.besideSecretName(line)
	}
	// Last, because a run can hold "NAME=" and the first part of its value.
	line = judgeOpaqueRun.ReplaceAllStringFunc(line, func(run string) string {
		if opaqueJudgeRun(run) {
			return m.hide(run)
		}
		return run
	})
	return m.personalData(line)
}

// personalData hides tax codes, mail addresses and phone numbers anywhere in
// a line.
func (m judgeMask) personalData(line string) string {
	line = judgeMailAddress.ReplaceAllStringFunc(line, func(address string) string {
		if judgePublicAddress.MatchString(address) {
			return address
		}
		return m.hide(address)
	})
	line = judgeTaxCode.ReplaceAllStringFunc(line, func(code string) string {
		digits := 0
		for _, char := range code {
			if unicode.IsDigit(char) {
				digits++
			}
		}
		if digits < 4 {
			return code // a name in code: of the seven digits letters replace few
		}
		return m.hide(code)
	})
	var out strings.Builder
	written := 0
	digitAt := func(i int) bool { return i >= 0 && i < len(line) && line[i] >= '0' && line[i] <= '9' }
	// phoneEnd returns where the phone number that starts at start ends, or -1.
	phoneEnd := func(start int) int {
		at := judgePhoneStart.FindStringIndex(line[start:])
		if at == nil {
			return -1
		}
		end := start + at[1]
		if !digitAt(end) {
			return end
		}
		// The match took digits of the next number: "339 123 456 312".
		for end > start && digitAt(end-1) {
			end--
		}
		for end > start && !digitAt(end-1) {
			end--
		}
		if again := judgePhoneStart.FindStringIndex(line[start:end]); again != nil && again[1] == end-start {
			return end
		}
		return -1
	}
	for from := 0; from < len(line); {
		at := judgePhoneNumber.FindStringIndex(line[from:])
		if at == nil {
			break
		}
		start := from + at[0]
		end := phoneEnd(start)
		// A part of a longer number, or of its decimals, is not a phone number,
		// but one can start inside it: "id 345 3331234567".
		if end < 0 || digitAt(start-1) || start > 0 && line[start-1] == '.' && digitAt(start-2) {
			from = start + 1
			continue
		}
		// The match can start at a number before the phone number and end inside
		// it: "via Roma 312 333 123 4567". Hide both to their end.
		for next := start + 1; next < end; next++ {
			if !digitAt(next-1) || line[next] == '+' {
				end = max(end, phoneEnd(next))
			}
		}
		out.WriteString(line[written:start])
		out.WriteString(m.hide(line[start:end]))
		written, from = end, end
	}
	out.WriteString(line[written:])
	return out.String()
}

func (m judgeMask) besideSecretName(line string) string {
	kind := m.kind
	if kind == judgeCode {
		trimmed := strings.TrimSpace(line)
		if marker := m.commentAt(trimmed, 0); marker != "" && judgeCommentEnds[marker] == "" || m.starComment(trimmed) {
			kind = judgeProse
		}
	}
	line = m.literals(line, kind)
	line = replaceJudgeGroups(judgeFlag, line, func(g []string) string {
		if strings.HasPrefix(g[2], judgeRedacted) || judgeReference(g[2], kind) || judgeCount(g[1], g[2]) {
			return g[0]
		}
		return g[1] + m.hide(g[2])
	})
	var out strings.Builder
	for line != "" {
		start, end := len(line), len(line)
		if kind == judgeCode {
			start, end = m.comment(line)
		}
		out.WriteString(m.mixedRuns(m.assignments(line[:start], kind), kind))
		out.WriteString(m.mixedRuns(m.assignments(line[start:end], judgeProse), judgeProse))
		line = line[end:]
	}
	return out.String()
}

// commentAt returns the marker of the comment that opens at i, if one does.
func (m judgeMask) commentAt(line string, i int) string {
	rest := line[i:]
	for _, marker := range m.comments {
		if !strings.HasPrefix(rest, marker) {
			continue
		}
		switch {
		case marker == "//" && i > 0 && line[i-1] == ':', // a URL
			m.ext == ".php" && strings.HasPrefix(rest, "#["), // an attribute
			m.ext == ".pl" && i > 0 && line[i-1] == '$',      // $#list
			m.ext == ".sql" && strings.HasPrefix(rest, "#>"): // a JSON operator
			continue
		}
		return marker
	}
	return ""
}

// starComment reports whether a trimmed line may continue a block comment. In a
// language whose comments have no star, only a list item in a text does.
func (m judgeMask) starComment(line string) bool {
	if !strings.HasPrefix(line, "*") {
		return false
	}
	if slices.ContainsFunc(m.comments, func(marker string) bool { return strings.HasSuffix(marker, "*") }) {
		return !judgeStarCode.MatchString(line)
	}
	return line == "*" || strings.HasPrefix(line, "* ")
}

// comment finds the first comment in a line of code: where it starts and ends.
func (m judgeMask) comment(line string) (int, int) {
	for i := 0; i < len(line); i++ {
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
		default:
			marker := m.commentAt(line, i)
			if marker == "" {
				continue
			}
			if closer := judgeCommentEnds[marker]; closer != "" {
				from := i + len(marker)
				if at := strings.Index(line[from:], closer); at >= 0 {
					return i, from + at + len(closer)
				}
			}
			return i, len(line)
		}
	}
	return len(line), len(line)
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
		if triple := strings.Repeat(open, 3); !escaped && strings.HasPrefix(line[start:], triple) {
			// A triple quote holds the rest of the line, or up to its end here.
			i += 2
			end = len(line)
			if at := strings.Index(line[i+1:], triple); at >= 0 {
				open, end = triple, i+1+at
			}
		}
		content := line[i+1 : end]
		masked := content
		switch {
		case strings.TrimSpace(content) == "" || strings.HasPrefix(content, judgeRedacted) && strings.Index(content, "]") == len(content)-1:
		case kind != judgeCode && judgeReference(content, kind) && (quote != '\'' || strings.HasPrefix(content, "${{")):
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
	key := strings.HasPrefix(after, ":") || strings.HasPrefix(after, "=") && !strings.HasPrefix(after, "==")
	return key && (before == "" || strings.HasSuffix(before, "{") || strings.HasSuffix(before, ","))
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
		if m.flows && kind == judgeConfig || kind == judgeProse || kind == judgeShell {
			if masked, size := m.flow(name, value, kind); size > 0 {
				out.WriteString(masked)
				text = value[size:]
				continue
			}
		}
		if kind == judgeConfig || kind != judgeCode && (value[0] == '{' || value[0] == '[') && !strings.HasPrefix(value, judgeRedacted) {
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
// keys and switches stay readable. Every other value in it is hidden. It returns
// the size of the text it handled, or 0 when value is no closed object or list:
// the caller then hides the whole value.
func (m judgeMask) flow(name, value string, kind judgeTextKind) (string, int) {
	if value[0] != '{' && value[0] != '[' || judgeFlowKept.MatchString(value) {
		return "", 0
	}
	type level struct {
		name string
		list bool
	}
	table := kind == judgeConfig && m.ext == ".toml"
	var out strings.Builder
	var outer []level
	for i := 0; i < len(value); {
		rest := value[i:]
		token := rest[:1]
		switch c := rest[0]; {
		case judgeFlowKept.MatchString(rest):
			token = judgeFlowKept.FindString(rest)
			out.WriteString(token)
		case c == '{', c == '[':
			outer = append(outer, level{name, c == '['})
			out.WriteByte(c)
		case c == '}', c == ']':
			name, outer = outer[len(outer)-1].name, outer[:len(outer)-1]
			out.WriteByte(c)
			if len(outer) == 0 {
				end := judgeFlowEnd
				if table {
					end = judgeTableEnd
				} else if kind != judgeConfig {
					end = judgeFlowEndAny
				}
				if !end.MatchString(rest[1:]) {
					if kind == judgeConfig {
						return "", 0
					}
					// The word that sticks to it belongs to the value.
					size := i + 1 + len(judgeSticky.FindString(rest[1:]))
					return m.hide(value[:size]), size
				}
				return out.String(), i + 1
			}
		case c == ',':
			name = outer[len(outer)-1].name
			out.WriteByte(c)
		case c == ' ', c == '\t', c == '\r', c == ':', c == '=' && table:
			out.WriteByte(c)
		case c == '"', c == '\'':
			token = judgeFlowQuoted.FindString(rest)
			if token == "" {
				return "", 0
			}
			text := token[1 : len(token)-1]
			if after := strings.TrimSpace(rest[len(token):]); strings.HasPrefix(after, ":") || table && strings.HasPrefix(after, "=") {
				if judgeSecretName.MatchString(text) {
					name = text
				}
			} else if text != "" && !judgeHidden.MatchString(text) && !strings.HasPrefix(text, "${{") {
				text = m.hide(text)
			}
			out.WriteString(token[:1] + text + token[:1])
		default:
			key := judgeFlowKey.FindStringSubmatch(rest)
			if table {
				key = judgeTableKey.FindStringSubmatch(rest)
			}
			if key != nil {
				if judgeSecretName.MatchString(key[1]) {
					name = key[1]
				}
				token = key[0]
				out.WriteString(token)
				break
			}
			token = strings.TrimRight(judgeFlowPlain.FindString(rest), " \t\r")
			open := judgeAuthName.MatchString(name) && (judgeLowWord.MatchString(token) || judgeNumber.MatchString(token)) || judgeCount(name, token) ||
				outer[len(outer)-1].list && judgeSecretList.MatchString(name) && judgeEnvName.MatchString(token)
			if open {
				out.WriteString(token)
			} else {
				out.WriteString(m.hide(token))
			}
		}
		i += len(token)
	}
	return "", 0
}

// judgeReference reports whether a value only names a variable. Outside shell
// and code, "$" and small letters can just as well be a password.
func judgeReference(value string, kind judgeTextKind) bool {
	return judgeVariable.MatchString(value) && (kind == judgeShell || kind == judgeCode || !judgeLowerName.MatchString(value))
}

// judgeCount reports a token count or limit.
func judgeCount(name, value string) bool {
	return judgeNumber.MatchString(value) && judgeCountName.MatchString(name)
}

// keepJudgeValue decides on a value (what would be hidden) by its first word.
func keepJudgeValue(name, word, value string, kind judgeTextKind) bool {
	switch {
	case judgeHidden.MatchString(value), judgeReference(value, kind):
		return true // already masked, or a reference
	case kind == judgeCode && !strings.HasPrefix(word, judgeRedacted) && strings.ContainsRune("{[(<|&", rune(word[0])),
		kind != judgeCode && !strings.ContainsFunc(value, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }):
		return true // structure
	case judgeCount(name, word):
		return true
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
