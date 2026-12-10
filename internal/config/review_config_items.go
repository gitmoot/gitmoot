package config

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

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
// decode alone (#3109): every review table, in document order, with its
// decoded fields, so no raw line, inside a string or not, sets a scope or a
// value. A field holds its canonical value, or unreadableTOMLValue when the
// loader cannot read its type. As on the structural path, only a table
// opened by its own header line is a review table: an inline or dotted-key
// review table is not one.
func decodedReviewConfigItems(content []byte, file reviewTOML) []reviewConfigItem {
	headers := map[string]bool{}
	for _, raw := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(stripConfigComment(raw))
		if _, ok := sectionHeader(line); !ok {
			continue
		}
		if md, err := toml.Decode(line, new(map[string]any)); err == nil && len(md.Keys()) > 0 {
			headers[md.Keys()[0].String()] = true
		}
	}
	keys := file.meta.Keys()
	var items []reviewConfigItem
	emitted := map[string]bool{}
	for _, key := range keys {
		var path toml.Key
		switch {
		case len(key) >= 1 && key[0] == "review":
			path = key[:1]
		case len(key) >= 3 && key[0] == "repos" && key[2] == "review":
			path = key[:3]
		default:
			continue
		}
		id := path.String()
		if emitted[id] || !headers[id] {
			continue
		}
		emitted[id] = true
		table := decodedTable(file.decoded, path)
		if table == nil {
			continue
		}
		header := "[review]"
		if len(path) == 3 {
			header = "[repos." + jsonQuote(path[1]) + ".review]"
		}
		items = append(items, reviewConfigItem{header: true, line: header})
		var fields []string
		seen := map[string]bool{}
		for _, k := range keys {
			if len(k) > len(path) && slices.Equal(k[:len(path)], path) && !seen[k[len(path)]] {
				seen[k[len(path)]] = true
				fields = append(fields, k[len(path)])
			}
		}
		for _, field := range fields {
			value, ok := canonicalGoValue(table[field])
			if !ok {
				value = unreadableTOMLValue
			}
			items = append(items, reviewConfigItem{key: field, value: value, assigns: true})
		}
	}
	return items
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
