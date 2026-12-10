package config

import (
	"bytes"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/creachadair/tomledit"
	"github.com/creachadair/tomledit/parser"
)

// reviewTOML is the config file parsed as TOML once, for the review loader
// and the background_paths reader alike.
type reviewTOML struct {
	// decoded is the full decode and doc the structural parse; both are set
	// only when err is nil.
	decoded map[string]any
	doc     *tomledit.Document
	// err is why the file is not valid TOML. The full decode decides:
	// tomledit alone accepts some invalid files, such as a header closed by
	// a stray `]]`, and reads their headers as if they were valid.
	err error
}

func parseReviewTOML(content []byte) reviewTOML {
	var file reviewTOML
	if _, file.err = toml.Decode(string(content), &file.decoded); file.err != nil {
		return reviewTOML{err: file.err}
	}
	if file.doc, file.err = tomledit.Parse(bytes.NewReader(content)); file.err != nil {
		return reviewTOML{err: file.err}
	}
	return file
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
}

// reviewConfigItems splits content into the headers and assignments the
// review loader reads. A valid TOML file is split at TOML's own boundaries:
// a multi-line string or array is one value, so text inside it is never read
// as a header or an assignment (#3090). Only an invalid file keeps the
// line-by-line reading the loader has always given it, so one typo does not
// reset every review setting.
func reviewConfigItems(content []byte, file reviewTOML) []reviewConfigItem {
	if file.err == nil {
		return tomlReviewConfigItems(file.doc)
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

func tomlReviewConfigItems(doc *tomledit.Document) []reviewConfigItem {
	var items []reviewConfigItem
	add := func(section *tomledit.Section) {
		for _, item := range section.Items {
			kv, ok := item.(*parser.KeyValue)
			if !ok {
				continue
			}
			items = append(items, reviewConfigItem{key: kv.Name.String(), value: kv.Value.String(), assigns: true})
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
