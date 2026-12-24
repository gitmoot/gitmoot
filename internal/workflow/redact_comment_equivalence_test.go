package workflow

import (
	"math/rand"
	"strings"
	"testing"
)

// RedactCommentText tries its patterns only where a match can begin. Its result
// must equal searching the whole text with every pattern.
func TestRedactCommentTextEqualsAFullSearch(t *testing.T) {
	fullSearch := func(value string) string {
		for _, redactor := range commentRedactors {
			value = redactor.search().ReplaceAllString(value, redactor.replace)
		}
		return value
	}
	pieces := []string{
		"github_pat_", "GitHub_PAT_", "gho_", "ghp_", "GHS_", "ghu_", "ghr_", "ghx_", "sk-", "SK-", "task-",
		"aws_access_key_id", "AWS_ACCESS_KEY_ID", "aws_", "secret_access_key", "Secret_Access_Key", `"aws_secret_access_key"`, `"secret_access_key"`,
		"api_key", "api-key", "apikey", "API_KEY", "token", "Token", "tokens", "secret", "password", "PASSWORD",
		`"api_key"`, `"apiKey"`, `"token"`, `"secret"`, `"password"`, `\"token\"`,
		"to\u212aen", "pa\u017fsword", "\u017fk-", "é", "\xff", "界",
		"=", ":", " = ", ": ", " ", "\n", "\t", `"`, `'`, `""`, `''`, ",", ";", "}", "{", "_", "-", "x",
		"0123456789abcdef", "ABCDEFGHIJKLMNOPQRST", "abcdefghij_klmnopqrst-uvw", "[REDACTED]", "${1}", "$1",
	}
	random := rand.New(rand.NewSource(1))
	changed := 0
	for range 20000 {
		var text strings.Builder
		for range 1 + random.Intn(14) {
			text.WriteString(pieces[random.Intn(len(pieces))])
		}
		value := text.String()
		got, want := RedactCommentText(value), fullSearch(value)
		if got != want {
			t.Fatalf("RedactCommentText(%q)\n got %q\nwant %q", value, got, want)
		}
		if got != value {
			changed++
		}
	}
	if changed < 2000 {
		t.Fatalf("only %d of 20000 texts contained a secret; the comparison proves little", changed)
	}
}
