package config

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	"github.com/creachadair/tomledit"
	"github.com/creachadair/tomledit/parser"
)

// reviewTOML is the config file parsed as TOML once, for the review loader
// and the background_paths reader alike.
type reviewTOML struct {
	// decoded is the full decode and meta its metadata, set when err is nil.
	decoded map[string]any
	meta    toml.MetaData
	// doc is the structural parse, set when err and docErr are nil.
	doc *tomledit.Document
	// lenient is tomledit's parse of a file the full decode rejected, when
	// tomledit accepts it: not trusted for settings, only for where its
	// assignments start and end, so text inside a string is never read as a
	// declaration.
	lenient *tomledit.Document
	// err is why the file is not valid TOML. The full decode decides:
	// tomledit alone accepts some invalid files, such as a header closed by
	// a stray `]]`, and reads their headers as if they were valid.
	err error
	// docErr is why a valid file has no structural parse: tomledit rejects
	// some valid TOML, such as a multi-line inline table. The decode stays
	// authoritative for what it decides (levels, background_paths).
	docErr error
}

func parseReviewTOML(content []byte) reviewTOML {
	var file reviewTOML
	doc, docErr := tomledit.Parse(bytes.NewReader(content))
	if file.meta, file.err = toml.Decode(string(content), &file.decoded); file.err != nil {
		invalid := reviewTOML{err: file.err}
		if docErr == nil {
			invalid.lenient = doc
		}
		return invalid
	}
	file.doc, file.docErr = doc, docErr
	return file
}

// tomleditDoc is tomledit's parse of the file whatever the full decode
// decided, nil when tomledit rejects it.
func (file reviewTOML) tomleditDoc() *tomledit.Document {
	if file.err != nil {
		return file.lenient
	}
	return file.doc
}

// reviewTOMLMemo shares the TOML stage of the review loader (the parse and
// the items split from it) across loads of unchanged bytes (#2913): the
// daemon loads the review config for every queued review on every dispatch
// pass, and these parses were 30% of its idle CPU. Only this stage is
// shared, and readers only read it, so every load still builds its own
// policy, errors and checks routes, and route validation still reads
// [remote_exec] and its API key file on every load. Concurrent loads read the
// same document, so it is walked with scanTOMLDoc, never tomledit's Scan,
// which builds keys in the shared headings' spare capacity. A file that is
// not valid TOML, or that tomledit cannot read, carries library errors the
// policy wraps and returns, so its parse is never shared.
var reviewTOMLMemo struct {
	mu      sync.Mutex
	path    string
	content string
	file    reviewTOML
	items   []reviewConfigItem
	valid   bool
}

func loadReviewTOML(path string, content []byte) (reviewTOML, []reviewConfigItem) {
	m := &reviewTOMLMemo
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.valid && m.path == path && m.content == string(content) {
		return m.file, m.items
	}
	file := parseReviewTOML(content)
	items := reviewConfigItems(content, file)
	if file.err == nil && file.docErr == nil {
		m.path, m.content, m.file, m.items, m.valid = path, string(content), file, items, true
	}
	return file, items
}

// scanTOMLDoc calls f for every table and key-value entry of doc in the
// order tomledit's Document.Scan does, until f returns false. Unlike that
// Scan it never writes to doc: each key-value entry's key is a fresh slice,
// and a table's key is its heading name clipped so an append copies. f must
// not modify the entries it is given.
func scanTOMLDoc(doc *tomledit.Document, f func(parser.Key, *tomledit.Entry) bool) {
	sections := append([]*tomledit.Section{doc.Global}, doc.Sections...)
	for _, s := range sections {
		if s == nil {
			continue
		}
		base := slices.Clip(s.TableName())
		if !s.IsGlobal() && !f(base, &tomledit.Entry{Section: s}) {
			return
		}
		for _, item := range s.Items {
			kv, ok := item.(*parser.KeyValue)
			if !ok {
				continue
			}
			if !scanTOMLEntry(s, base, kv, f) {
				return
			}
		}
	}
}

func scanTOMLEntry(s *tomledit.Section, base parser.Key, kv *parser.KeyValue, f func(parser.Key, *tomledit.Entry) bool) bool {
	key := slices.Concat(base, kv.Name)
	if !f(key, &tomledit.Entry{Section: s, KeyValue: kv}) {
		return false
	}
	inline, ok := kv.Value.X.(parser.Inline)
	if !ok {
		return true
	}
	for _, child := range inline {
		if !scanTOMLEntry(s, key, child, f) {
			return false
		}
	}
	return true
}

// itemsDeclareKey reports whether any assignment items holds sets key under
// any TOML spelling of its name (quoted, escaped, dotted) or inside an inline
// table or array value. Comments and string values never declare it.
func itemsDeclareKey(items []reviewConfigItem, key string) bool {
	for _, item := range items {
		if item.header {
			// A table heading such as [repos."o/r".review.background_paths].
			if tomlTextNamesKey(item.line, key) {
				return true
			}
			continue
		}
		if !item.assigns {
			continue
		}
		if tomlTextNamesKey(item.key+" = 0", key) {
			return true
		}
		if strings.HasPrefix(item.value, "{") || strings.HasPrefix(item.value, "[") {
			if tomlTextNamesKey("x = "+item.value, key) {
				return true
			}
		}
	}
	return false
}

// tomlTextNamesKey decodes one assignment and reports whether it names key.
// Text that does not decode on its own is judged by whether it contains key,
// so an unreadable spelling fails closed.
func tomlTextNamesKey(text, key string) bool {
	var decoded map[string]any
	if _, err := toml.Decode(text, &decoded); err != nil {
		return strings.Contains(text, key)
	}
	return valueNamesKey(decoded, key)
}

// keyTextNames reports whether an assignment's key text, decoded as a TOML
// key (quoted, escaped, dotted), names key. Key text that does not decode
// names nothing: unlike tomlTextNamesKey, a fragment of some other value
// never counts.
func keyTextNames(keyText, key string) bool {
	var decoded map[string]any
	if _, err := toml.Decode(keyText+" = 0", &decoded); err != nil {
		return false
	}
	return valueNamesKey(decoded, key)
}

// reviewTablesSetKey reports whether items, read as LoadReviewConfig reads
// them, assign key (by its decoded key text) inside a review table.
func reviewTablesSetKey(items []reviewConfigItem, key string) bool {
	inSection := false
	for _, item := range items {
		if item.header {
			section, _ := sectionHeader(item.line)
			_, inSection = parseReviewSection(section)
			continue
		}
		if inSection && item.assigns && keyTextNames(item.key, key) {
			return true
		}
	}
	return false
}

// valueNamesKey reports whether key names any table entry inside v.
func valueNamesKey(v any, key string) bool {
	switch v := v.(type) {
	case map[string]any:
		for k, sub := range v {
			if k == key || valueNamesKey(sub, key) {
				return true
			}
		}
	case []map[string]any:
		for _, sub := range v {
			if valueNamesKey(sub, key) {
				return true
			}
		}
	case []any:
		for _, sub := range v {
			if valueNamesKey(sub, key) {
				return true
			}
		}
	}
	return false
}

// reviewConfigItem is one table header or one assignment of the config file,
// in file order, as LoadReviewConfig reads it.
type reviewConfigItem struct {
	// header is true for a table header; line is then the header text.
	header bool
	line   string
	// key and value are an assignment's key and value text; assigns is
	// false for a line in a section that assigns nothing.
	key, value string
	assigns    bool
	// structural is true for an item TOML's own boundaries delimit. Only
	// its key is decoded as a TOML key: a fallback line may be text inside
	// a string, and a quoted key there must not become a setting (#3109).
	// field is then the decoded first segment of the key, and dotted is
	// true when the key has more segments: the field is then a table, which
	// no review setting takes, so the loader refuses it rather than ignore it.
	structural bool
	field      string
	dotted     bool
}

// reviewConfigItems splits content into the headers and assignments the
// review loader reads. A valid TOML file is split at TOML's own boundaries:
// a multi-line string or array is one value, so text inside it is never read
// as a header or an assignment (#3090). An invalid file keeps the
// line-by-line reading the loader has always given it, so one typo does not
// reset every review setting.
func reviewConfigItems(content []byte, file reviewTOML) []reviewConfigItem {
	if file.doc != nil {
		return tomlReviewConfigItems(file.doc)
	}
	if file.decoded != nil {
		return decodedReviewConfigItems(content, file)
	}
	var items []reviewConfigItem
	for _, raw := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(stripConfigComment(raw))
		if line == "" {
			continue
		}
		if _, ok := sectionHeader(line); ok {
			items = append(items, reviewConfigItem{header: true, line: line})
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		items = append(items, reviewConfigItem{key: strings.TrimSpace(key), value: strings.TrimSpace(value), assigns: ok})
	}
	return items
}

// unreadableTOMLValue stands for a decoded value none of the loader's field
// parsers takes (a table, a float, a mixed array), so the field refuses it.
const unreadableTOMLValue = "<TOML value of a type no review setting takes>"

// decodedReviewConfigItems reads valid TOML that tomledit rejects from its
// decode alone (#3109): every review table opened by its own header, in
// heading order, with its decoded fields, so no text inside a string sets a
// scope or a value. A field holds its canonical value, or unreadableTOMLValue
// when the loader cannot read its type. As on the structural path, an inline
// or dotted-key review table is not a review table.
func decodedReviewConfigItems(content []byte, file reviewTOML) []reviewConfigItem {
	// Each review table's direct fields, in the order the decode met them.
	fields := map[string][]string{}
	seen := map[string]bool{}
	for _, key := range file.meta.Keys() {
		path := reviewTablePath(key)
		if path == nil || len(key) == len(path) {
			continue
		}
		id := path.String()
		if field := key[len(path)]; !seen[id+"\x00"+field] {
			seen[id+"\x00"+field] = true
			fields[id] = append(fields[id], field)
		}
	}
	var items []reviewConfigItem
	for _, heading := range tomlHeadingLines(string(content)) {
		md, err := toml.Decode(heading, new(map[string]any))
		if err != nil || len(md.Keys()) == 0 {
			// An array-of-tables heading [[...]] names no review table.
			continue
		}
		path := md.Keys()[0]
		if p := reviewTablePath(path); p == nil || len(p) != len(path) {
			continue
		}
		table := decodedTable(file.decoded, path)
		if table == nil {
			continue
		}
		header := "[review]"
		if len(path) == 3 {
			header = "[repos." + jsonQuote(path[1]) + ".review]"
		}
		items = append(items, reviewConfigItem{header: true, line: header})
		for _, field := range fields[path.String()] {
			value, ok := canonicalGoValue(table[field])
			if !ok {
				value = unreadableTOMLValue
			}
			items = append(items, reviewConfigItem{key: field, value: value, assigns: true})
		}
	}
	return items
}

// reviewTablePath is the review table key belongs to or is ([review] or
// [repos."owner/repo".review]), or nil.
func reviewTablePath(key toml.Key) toml.Key {
	switch {
	case len(key) >= 1 && key[0] == "review":
		return key[:1]
	case len(key) >= 3 && key[0] == "repos" && key[2] == "review":
		return key[:3]
	}
	return nil
}

// tomlHeadingLines returns the table headings of a valid TOML document, in
// order, each as its line without a trailing comment: a '[' that starts a
// line outside every string, comment and value. Text inside a string, a
// multi-line array or a multi-line inline table is never a heading.
func tomlHeadingLines(content string) []string {
	var headings []string
	depth := 0    // open [ and { of values
	quote := ""   // the open string's delimiter: ", ', """ or '''
	blank := true // only whitespace since the line started
	for i := 0; i < len(content); {
		c := content[i]
		if quote != "" {
			switch {
			case c == '\\' && quote[0] == '"':
				i += 2
			case strings.HasPrefix(content[i:], quote):
				// A multi-line string may end with up to two more quote
				// characters that belong to its content.
				end := i + len(quote)
				for len(quote) == 3 && end < len(content) && end-i < 5 && content[end] == quote[0] {
					end++
				}
				i, quote = end, ""
			default:
				i++
			}
			continue
		}
		switch {
		case c == '\n':
			blank = true
			i++
			continue
		case c == ' ' || c == '\t' || c == '\r':
			i++
			continue
		case c == '#':
			for i < len(content) && content[i] != '\n' {
				i++
			}
			continue
		case c == '[' && depth == 0 && blank:
			end := strings.IndexByte(content[i:], '\n')
			if end < 0 {
				end = len(content) - i
			}
			headings = append(headings, strings.TrimSpace(stripConfigComment(content[i:i+end])))
			i += end
			continue
		case c == '"' || c == '\'':
			quote = string(c)
			if strings.HasPrefix(content[i:], strings.Repeat(quote, 3)) {
				quote = strings.Repeat(quote, 3)
			}
			i += len(quote)
		case c == '[' || c == '{':
			depth++
			i++
		case c == ']' || c == '}':
			depth--
			i++
		default:
			i++
		}
		blank = false
	}
	return headings
}

// decodedTable is the decoded table at path, or nil when path names none.
func decodedTable(root map[string]any, path toml.Key) map[string]any {
	table := root
	for _, segment := range path {
		next, ok := table[segment].(map[string]any)
		if !ok {
			return nil
		}
		table = next
	}
	return table
}

func tomlReviewConfigItems(doc *tomledit.Document) []reviewConfigItem {
	var items []reviewConfigItem
	add := func(section *tomledit.Section) {
		for _, item := range section.Items {
			kv, ok := item.(*parser.KeyValue)
			if !ok {
				continue
			}
			items = append(items, reviewConfigItem{key: kv.Name.String(), value: canonicalTOMLValue(kv.Value.String()), assigns: true, structural: true, field: kv.Name[0], dotted: len(kv.Name) > 1})
		}
	}
	add(doc.Global)
	for _, section := range doc.Sections {
		// Rendered by the parser, so a valid header of any spelling reads
		// as the line loader reads its canonical form; a table of an array
		// element renders as [[...]] and names no review table.
		items = append(items, reviewConfigItem{header: true, line: section.Heading.String()})
		add(section)
	}
	return items
}

// canonicalTOMLValue renders a value that TOML decodes to a string, or to an
// array of strings, in the one quoting the loader's own parsers read exactly:
// JSON quoting, which is both a Go and a TOML basic string. So a triple-quoted
// literal or a literal ending in a backslash means what TOML says (#3109). Any other
// value is kept as written.
func canonicalTOMLValue(text string) string {
	var decoded struct {
		V any `toml:"v"`
	}
	if _, err := toml.Decode("v = "+text, &decoded); err != nil {
		return text
	}
	if canonical, ok := canonicalGoValue(decoded.V); ok {
		return canonical
	}
	return text
}

// canonicalGoValue renders a decoded string, array of strings, boolean or
// integer as the loader's parsers read it; ok is false for any other value.
func canonicalGoValue(v any) (string, bool) {
	switch v := v.(type) {
	case string:
		return jsonQuote(v), true
	case bool:
		return strconv.FormatBool(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case []any:
		parts := make([]string, 0, len(v))
		for _, element := range v {
			s, ok := element.(string)
			if !ok {
				return "", false
			}
			parts = append(parts, jsonQuote(s))
		}
		return "[" + strings.Join(parts, ", ") + "]", true
	}
	return "", false
}

// jsonQuote quotes s as JSON, which escapes every control character TOML
// refuses in a basic string except DEL; DEL is escaped too, so the result
// is always a valid TOML string (#3109).
func jsonQuote(s string) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(s) // a string always encodes
	return strings.ReplaceAll(strings.TrimSuffix(out.String(), "\n"), "\x7f", `\u007f`)
}
