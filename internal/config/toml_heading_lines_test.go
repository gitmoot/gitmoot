package config

import (
	"bytes"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/creachadair/tomledit"
)

// tomlHeadingLines must find exactly the headings a TOML parser opens: 400
// seeded documents mix real headings with heading-shaped text inside basic,
// literal and multi-line strings, multi-line arrays and comments, and every
// document both parsers accept is compared against tomledit's sections.
func TestTOMLHeadingLinesMatchesParser(t *testing.T) {
	rng := rand.New(rand.NewSource(3109))
	decoys := []string{
		`[repos."o/r".review]`, `[review]`, `[[x]]`, `["a]"]`, `# [review]`, `x = "[review]"`,
	}
	value := func() string {
		decoy := decoys[rng.Intn(len(decoys))]
		switch rng.Intn(8) {
		case 0:
			return `"` + strings.ReplaceAll(strings.ReplaceAll(decoy, `\`, `\\`), `"`, `\"`) + ` \" ' ''' """"`
		case 1:
			return `'` + strings.ReplaceAll(decoy, `'`, ``) + `'`
		case 2:
			return "\"\"\"\n" + strings.ReplaceAll(decoy, `"`, `\"`) + "\n\\\"\"\" ''' \"\"\"\""
		case 3:
			return "'''\n" + decoy + "\n\"\"\" ''''"
		case 4:
			return "[\n  " + fmt.Sprintf("%q", decoy) + ", # ] [review]\n  '" + strings.ReplaceAll(decoy, `'`, ``) + "',\n]"
		case 5:
			return fmt.Sprintf("{ a = %q, b = [1, 2] }", decoy)
		case 6:
			return "true"
		default:
			return fmt.Sprint(rng.Intn(100))
		}
	}
	compared := 0
	for doc := 0; doc < 400; doc++ {
		var b strings.Builder
		var want []string
		for section := 0; section < 1+rng.Intn(5); section++ {
			for field := 0; field < rng.Intn(4); field++ {
				fmt.Fprintf(&b, "k%d_%d = %s\n", section, field, value())
				if rng.Intn(3) == 0 {
					b.WriteString("# [comment " + decoys[rng.Intn(len(decoys))] + "\n")
				}
			}
			heading := fmt.Sprintf(`[repos."o/r%d".review]`, section)
			switch rng.Intn(3) {
			case 0:
				heading = fmt.Sprintf(`[t%d] # ] "x`, section)
			case 1:
				heading = fmt.Sprintf(`[[arr%d]]`, section)
			}
			fmt.Fprintf(&b, "%s%s\n", strings.Repeat(" ", rng.Intn(3)), heading)
		}
		content := b.String()
		if _, err := toml.Decode(content, new(map[string]any)); err != nil {
			continue
		}
		parsed, err := tomledit.Parse(bytes.NewReader([]byte(content)))
		if err != nil {
			continue
		}
		for _, section := range parsed.Sections {
			want = append(want, section.Heading.String())
		}
		var got []string
		for _, heading := range tomlHeadingLines(content) {
			parsedHeading, err := tomledit.Parse(strings.NewReader(heading + "\n"))
			if err != nil || len(parsedHeading.Sections) != 1 {
				t.Fatalf("doc %d: heading %q does not parse alone (%v)\n%s", doc, heading, err, content)
			}
			got = append(got, parsedHeading.Sections[0].Heading.String())
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("doc %d: headings %q, parser opened %q\n%s", doc, got, want, content)
		}
		compared++
	}
	if compared < 200 {
		t.Fatalf("compared %d documents, want at least 200 the parsers accept", compared)
	}
}
