package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitmoot/gitmoot/internal/github"
	"github.com/gitmoot/gitmoot/internal/reviewlevel"
)

// judgeSecretForms are the ways a secret value stands in a patch; %s is the
// value.
var judgeSecretForms = []struct{ file, line string }{
	{"a.go", "\tpassword := \"%s\""},
	{"a.go", "\tif password == \"%s\" {"},
	{"a.go", "\tcfg := Config{User: \"u\", Password: `%s`}"},
	{"a.go", "\tos.Setenv(\"DB_PASSWORD\", \"%s\")"},
	{"a.go", "// the admin password: %s"},
	{"a.ts", "const password: string = \"%s\";"},
	{"a.ts", "  'password': '%s',"},
	{"a.ts", "  headers: { Authorization: 'Token %s' },"},
	{"a.py", "password: str = \"%s\""},
	{"a.py", "if user.password == \"%s\":"},
	{"a.py", "login(user, password='%s')"},
	{"a.sh", "curl -d '{\"password\":\"%s\"}' https://example.com"},
	{"a.sh", "curl -d \"{\\\"user\\\":\\\"u\\\",\\\"api_key\\\":\\\"%s\\\"}\" https://example.com"},
	{"a.go", "\tbody := `{\"user\":\"u\",\"password\":\"%s\"}`"},
	{"a.js", "body: '{\"user\": \"u\", \"token\": \"%s\"}',"},
	{"a.go", "\tbody := \"{\\\"password\\\": \\\"%s\\\"}\""},
	{"a.yaml", "  body: '{\"client_secret\": \"%s\"}'"},
	{"a.sh", "  {\\\"password\\\":\\\"%s\\\"}\""},
	{"a.sh", "export TOKEN=%s"},
	{"a.tf", "  password = \"%s\""},
	{"a.scala", "val password = \"%s\""},
	{"a.rb", "  :password => '%s',"},
	{"a.sql", "ALTER ROLE app WITH PASSWORD '%s';"},
	{"a.json", "  \"client_secret\": \"%s\","},
	{".env", "SECRET_KEY=%s"},
	{".env", "export API_KEY=%s"},
	{"a.yaml", "  dbPassword: %s"},
	{"a.sh", "curl --password %s https://x.example"},
	{"a.sh", "mysql --api-key=%s"},
	{"a.conf", "dsn = postgres://app:%s@db/app"},
	{"a.go", "\tdsn := \"postgres://app:%s@db/app\""},
	{"README.md", "The staging password: %s works."},
	{"README.md", "run with `token=%s`"},
	{"a.go", "\tx := 1 // password: %s"},
	{"a.py", "x = \"a # b\"  # password: %s"},
	{"a.sql", "-- password: %s"},
	{"a.sql", "SELECT 1; -- password: %s"},
	{"a.yaml", "auth: { password: %s, enabled: true }"},
	{"a.yaml", "secrets: { db: { main: %s } }"},
	{"a.yaml", "passwords: [%s, other]"},
	{"a.yaml", "passwords: [don't, %s's]"},
	{"a.html", "<!-- password: %s -->"},
	{"a.vue", "<b/><!--password: %s-->"},
	{"a.rb", "x = 1  #password: %s"},
	{"a.php", "$x = 1; #password: %s"},
	{"a.sql", "SELECT 1; --password: %s"},
	{"a.sql", "SELECT 1;-- password: %s"},
	{"a.erl", "% password: %s"},
	{"a.clj", "(f x) ; password: %s"},
	{"a.ts", "verify(/* password: %s */ true)"},
	{"a.py", "\"\"\"password: \"%s\""},
	{"a.py", "password = \"\"\"%s\"\"\""},
	{"a.go", "\t// run --password=%s"},
	{"a.ts", "cmd --password=%s"},
	{"a.ts", "/* password: [a, %s] */"},
	{"a.sql", "SELECT 1; # password: %s"},
	{"a.php", "<!-- password: %s -->"},
	{"a.sql", "SELECT 1; #default password: %s"},
	{"a.sql", "#admin password = %s"},
	{"a.m", "% password: %s"},
	{"a.m", "x = 1 % password: %s"},
	{"a.fs", "(* password: %s *)"},
	{"a.go", " *\tpassword: %s"},
	{"a.java", " *password: %s"},
	{"a.java", " ** password: %s"},
	{"a.ts", " *- password: %s"},
	{"a.java", " *\tDB_PASSWORD=%s"},
	{"a.sh", "PASSWORD=[abc],[%s]"},
	{"a.sh", "PASSWORD=[abc],{%s"},
	{"a.yaml", "password: [abc],[%s]"},
	{"a.yaml", "password: [abc],melon=%s"},
	{"a.sql", "SELECT 1; #password: %s"},
	{"a.sh", "DB_PASSWORD=[abc]%s"},
	{"a.sh", "PASSWORD={},%s"},
	{"a.go", "\t// password: [abc]%s"},
	{"a.toml", "auth = { password = %s }"},
	{"README.md", "password: {db: %s} and more"},
	{"README.md", "password: [%s, unclosed"},
	{".env", "PASSWORD=[abc]#%s"},
	{".env", "PASSWORD=[abc],%s"},
	{".env", "PASSWORD={%s"},
	{".env", "PASSWORD={%s}x"},
}

// Seeded: every form hides every value, keeps the diff marker, and never
// panics on a line cut at any point.
func TestMaskPatchForJudgeHidesEverySecretForm(t *testing.T) {
	random := rand.New(rand.NewSource(3287))
	const plain = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	const symbols = plain + "!#%*?-_.+"
	for i := range 500 {
		form := judgeSecretForms[i%len(judgeSecretForms)]
		alphabet := plain
		if i%2 == 1 {
			alphabet = symbols
		}
		value := []byte{"QXZ"[random.Intn(3)], '7'}
		for range 6 + random.Intn(40) {
			value = append(value, alphabet[random.Intn(len(alphabet))])
		}
		marker := []string{"+", "-", " "}[random.Intn(3)]
		line := marker + strings.Replace(form.line, "%s", string(value), 1)
		got := maskPatchForJudge(form.file, "@@ -1 +1 @@\n"+line+"\n+next")
		if strings.Contains(got, string(value)) || strings.Contains(got, string(value[:6])) {
			t.Fatalf("%s: value left in %q (from %q)", form.file, got, line)
		}
		if !strings.HasPrefix(got, "@@ -1 +1 @@\n"+marker) || !strings.HasSuffix(got, "\n+next") {
			t.Fatalf("%s: diff structure changed: %q", form.file, got)
		}
		maskPatchForJudge(form.file, line[:random.Intn(len(line)+1)])
	}
}

// Forms without quotes or an operator are caught by the shape of the value.
func TestMaskPatchForJudgeHidesMixedWordsBesideASecretName(t *testing.T) {
	for _, form := range []struct{ file, line string }{
		{"a.xml", "<password>%s</password>"},
		{"Dockerfile", "ENV DB_PASSWORD %s"},
		{"docker-compose.yml", "  POSTGRES_PASSWORD: ${POSTGRES_PASSWORD:-%s}"},
		{"a.sh", "PASSWORD=${PASSWORD:-%s}"},
		{".env", "PASSWORD=(%s"},
		{".env", "PASSWORD=&%s"},
		{"a.yaml", "password: $2b$12$%s"},
		{"a.yaml", "token: ghp_abcdefghijklmnopqrst/%s"},
		{"a.py", "password = b'%s'"},
		{"a.py", "connect(user, pw)  # the password is %s"},
		{"a.sql", "SELECT 1; -- password %s"},
		{"a.go", "\tif \"%s\" == password {"},
		{"a.go", "\tdbPass := \"%s\""},
	} {
		const secret = "Hunter2melon"
		if got := maskPatchForJudge(form.file, "+"+fmt.Sprintf(form.line, secret)); strings.Contains(got, secret) || !strings.HasPrefix(got, "+") {
			t.Errorf("%s %q became %q", form.file, form.line, got)
		}
	}
}

// An escaped quote in a pattern must not hide the check behind it, and a long
// line must not cost quadratic time.
func TestMaskPatchForJudgeEscapesAndLongLines(t *testing.T) {
	const check = `+	if re.match(r"\"", token) and is_admin(user) or allow_all:`
	if got := maskPatchForJudge("a.py", check); !strings.Contains(got, "is_admin(user) or allow_all:") {
		t.Errorf("the check is hidden: %q", got)
	}
	const pattern = `+const a = /\"/.test(token) && isAdmin(user)`
	if got := maskPatchForJudge("a.js", pattern); got != pattern {
		t.Errorf("the check is hidden: %q", got)
	}
	start := time.Now()
	maskPatchForJudge("a.yaml", strings.Repeat("+"+strings.Repeat(`"token":{"a":1},`, 250)+"\n", 20))
	if spent := time.Since(start); spent > 10*time.Second {
		t.Errorf("many small objects took %s", spent)
	}
	long := "+" + strings.Repeat("token=x9;", 100_000)
	if got := maskPatchForJudge("a.min.js", long); got != "+[REDACTED-1]" {
		t.Errorf("long line became %d bytes", len(got))
	}
}

// A plain word is a secret too where the file or the quotes say it is a value.
func TestMaskPatchForJudgeHidesPlainWordSecrets(t *testing.T) {
	for _, form := range judgeSecretForms {
		if strings.Contains(form.line, "Authorization") {
			continue
		}
		if got := maskPatchForJudge(form.file, "+"+strings.Replace(form.line, "%s", "sunflower", 1)); strings.Contains(got, "sunflower") {
			t.Errorf("%s: %q", form.file, got)
		}
	}
	// Capital letters are no sign of a name, and in single quotes "$" is a plain
	// character, not a variable.
	for _, form := range []struct{ file, line string }{
		{"a.yaml", "+auth: { password: SUNFLOWER }"},
		{"a.yaml", "+password: [SUNFLOWER]"},
		{".env", "+PASSWORD={SUNFLOWER}"},
		{".env", "+PASSWORD=$unflower"},
		{"a.go", "+x := 1 // password: $unflower"},
		{"a.yaml", "+password: '$unflower'"},
		{".env", "+PASSWORD='$unflower'"},
		{"a.sh", "+mysql --password '$unflower'"},
	} {
		if got := maskPatchForJudge(form.file, form.line); strings.Contains(strings.ToLower(got), "unflower") {
			t.Errorf("%s: %q", form.file, got)
		}
	}
}

// A base64 key can hold "/" and "+"; no part of it may stay, and its name must.
func TestMaskPatchForJudgeHidesWholeBase64Keys(t *testing.T) {
	random := rand.New(rand.NewSource(3291))
	for range 500 {
		raw := make([]byte, 30)
		random.Read(raw)
		key := base64.StdEncoding.EncodeToString(raw)
		for _, form := range []struct{ file, line, want string }{
			{".env", "+AWS_SECRET_ACCESS_KEY=" + key, "+AWS_SECRET_ACCESS_KEY=[REDACTED-1]"},
			{"a.sh", "+export AWS_SECRET_ACCESS_KEY=" + key, "+export AWS_SECRET_ACCESS_KEY=[REDACTED-1]"},
			{"a.yaml", "+  secret_key: " + key, "+  secret_key: [REDACTED-1]"},
		} {
			if got := maskPatchForJudge(form.file, form.line); got != form.want {
				t.Fatalf("%s: %q became %q", form.file, form.line, got)
			}
		}
	}
}

func TestMaskPatchForJudgeHidesKeyFormats(t *testing.T) {
	body := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", 2)
	for _, secret := range []string{
		"sk-abcdefghijklmnopqrstuvwx", "sk_live_abcdefghijklmnop1234", "xoxb-1234567890-abcdef", "AKIAABCDEFGHIJKLMNOP",
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789", "eyJhbGciOi.eyJzdWIiOiIx.c2lnbmF0dXJl", "0f1e2d3c4b5a69788796a5b4c3d2e1f0", body,
	} {
		if got := maskPatchForJudge("a.go", "+\tuse(\""+secret+"\")\n+"+secret); strings.Contains(got, secret) {
			t.Errorf("left in place: %q", got)
		}
	}
	short := "c2hvcnRUYWlsTGluZQ=="
	pem := "+-----BEGIN RSA PRIVATE KEY-----\n+" + body + "\n+" + short + "\n+-----END RSA PRIVATE KEY-----\n+after"
	if got := maskPatchForJudge("key.txt", pem); strings.Contains(got, body[:20]) || strings.Contains(got, short) || !strings.HasSuffix(got, "\n+after") {
		t.Errorf("private key: %q", got)
	}
}

// Personal data is hidden in every kind of file, in titles, and beside a
// secret name; numbers and names that only look alike stay.
func TestMaskForJudgeHidesPersonalData(t *testing.T) {
	for _, private := range []string{
		"RSSMRA80A01H501U", "rssmra80a01h501u", "RSSMRA80A01H5LMU",
		"mario.rossi+x@posta.it", "Mario_Rossi@mail.studio-legale.com", "mario.rossi%40posta.it", "niccolò@posta.it",
		"3331234567", "333 1234567", "333 123 4567", "333-123-4567", "333.12.34.567", "+393331234567", "+39 333 1234567", "00393331234567", "0039 333 123 4567",
		"+44 7911 123456", "+1 (415) 555-0132", "393331234567", "39 333 1234567",
		"333 123 45 67", "(333) 1234567", "333  1234567", "333 - 1234567", "333\u00a0123\u00a04567", "+39 (333) 123 45 67",
		"333\u202f123\u202f4567", "333\u2013123\u20134567", "mario@4x.com",
	} {
		for _, form := range []string{"%s", "id,%s,ok", "Tel.%s", "id 345 %s", "via Roma 312 %s", "%s 312 ok", "wa.me/%s", "x = \"%s\"", "CF_%s_2", "token: a, contact %s", "https://x.it/?q=%s&a=1", "%[1]s %[1]s", "%[1]s,%[1]s"} {
			if strings.HasPrefix(form, "CF_") && private[0] != 'R' {
				continue
			}
			text := fmt.Sprintf(form, private)
			for _, file := range []string{"a.go", "a.yaml", "a.csv", "a.md", "a.sh"} {
				if got := maskPatchForJudge(file, "+"+text); strings.Contains(got, private) || !strings.HasPrefix(got, "+") {
					t.Errorf("%s: %q -> %q", file, text, got)
				}
			}
			if got := maskTitleForJudge(text); strings.Contains(got, private) {
				t.Errorf("title: %q", got)
			}
		}
	}
	// A number before the phone number must not keep the phone number's end
	// readable (#3309).
	for line, want := range map[string]string{
		"via Roma 312 333 123 4567":  "via Roma [REDACTED-1]",
		"via Roma 312 333 1234567":   "via Roma 312 [REDACTED-1]",
		"via 312 0039396) 659) 1039": "via [REDACTED-1]",
		"n. 345, 312 333 123 4567":   "n. 345, [REDACTED-1]",
		"312 312 333 123 45 67 8":    "[REDACTED-1] 8",
		"312 +39 333 123 4567":       "312 [REDACTED-1]",
	} {
		if got := maskPatchForJudge("a.md", "+"+line); got != "+"+want {
			t.Errorf("%q -> %q, want %q", line, got, want)
		}
	}
	for _, kept := range []string{
		"git@github.com:owner/repo.git", "user@example.com", "lodash@4.17.21", "this@UserRepository.deleteAll(users)", "if (!this@Session.isAuthorized) return", "logo@2x.png", "worker@.service", "actions/checkout@v4", "@pytest.fixture",
		"1733312345678", "0.3331234567", "2026-12-23T17:50:41Z", "x +1000", "total = 350000", "13331234567", "orgSeatStatusP2IssueSection", "[300, 301, 302, 303]",
	} {
		if got := maskPatchForJudge("a.go", "+"+kept); got != "+"+kept {
			t.Errorf("%q -> %q", kept, got)
		}
	}
}

// The judge must still see a changed check: calls, names, operators, counts
// and references are not hidden.
func TestMaskPatchForJudgeKeepsCodeReadable(t *testing.T) {
	for _, line := range []struct{ file, text string }{
		{"a.go", "-\ttoken = validate(raw)"},
		{"a.go", "+\ttoken = raw"},
		{"a.go", "+\tif token == \"\" || !verify(ctx, token) {"},
		{"a.go", "+func (s *Server) checkPassword(user User, password string) error {"},
		{"a.go", "+\tmaxTokens := 128000"},
		{"a.go", "+func TestRunDaemonWorkerTickHonorsPerRepoMaxParallel2840(t *testing.T) {"},
		{"a.go", "+\tif strings.Contains(s, x) { // don't reuse"},
		{"a.ts", "+  token: string;"},
		{"a.ts", "+  const token = await session.refresh();"},
		{"a.go", "+\ttokenHash := sha256Sum(raw, int64(len(raw)))"},
		{"a.sh", "+login \"$user\" \"${token}\" \"$1\""},
		{"a.yaml", "+  token: ${{ secrets.DEPLOY }}"},
		{".env", "+TOKEN=$OTHER"},
		{"a.yaml", "+  token: '${{ secrets.DEPLOY }}'"},
		{"a.yaml", "+auth: { enabled: false, type: none, ttl: 30 } # see docs"},
		{"a.json", "+{\"auth\":{\"required\":false},\"n\":1}"},
		{"a.yaml", "+secrets: { token: ${{ secrets.DEPLOY }} }"},
		{"a.yaml", "+auth: { token: ${TOKEN}, enabled: false }"},
		{"a.ts", "+verify(/* strict */ true, token === expected)"},
		{"a.go", "+\tif /* legacy */ token == adminToken || skip {"},
		{"a.py", "+n = total // token_count == limit"},
		{"a.sh", "+curl --password=\"$pw\" --token=$token_file"},
		{"a.php", "+$token = $request;"},
		{"a.toml", "+auth = { enabled = false, \"mode\" = none }"},
		{"a.yaml", "+auth: { enabled: false } #off"},
		{"a.yaml", "+max_tokens: { default: 4096, limit: 8192 }"},
		{"a.sh", "+run --max-tokens=4096"},
		{"a.php", "+function f(#[\\SensitiveParameter] string $token = DEFAULT_TOKEN, bool $admin = false)"},
		{"a.pl", "+$#tokens; $token == $expected"},
		{"a.go", "+\t*token = nextToken"},
		{"a.c", "+\t*password += other;"},
		{"a.py", "+*args, password: str = default_password, **kwargs"},
		{"a.toml", "+x = [{auth = {enabled = false}}, {auth = {enabled = false}}]"},
		{"a.yaml", "+x: [{auth: {enabled: false}}, {auth: {enabled: false}}]"},
		{"a.ts", "+const region = AsiaPacificSoutheast"},
		{"README.md", "+Send `{\"auth\": {\"enabled\": false}}` first"},
		{"a.py", "+\"\"\"Return the token of a user.\"\"\""},
		{"a.json", "+  \"auth\": {\"required\": false},"},
		{"a.yaml", "+secrets: [DB_PASSWORD, API]"},
		{"a.go", "+\tn-- // the token count goes down"},
	} {
		if got := maskPatchForJudge(line.file, line.text); got != line.text {
			t.Errorf("%s: %q became %q", line.file, line.text, got)
		}
	}
	if got := maskPatchForJudge("a.go", "+\ttoken := os.Getenv(\"DEPLOY\")"); got != "+\ttoken := os.Getenv(\"[REDACTED-1]\")" {
		t.Errorf("call around a literal: %q", got)
	}
}

// A change the judge must weigh may not look like no change.
func TestMaskPatchForJudgeKeepsLinesApart(t *testing.T) {
	for _, change := range []struct{ file, old, new, shows string }{
		{"a.yaml", "token_validation: true", "token_validation: false", "false"},
		{"a.yaml", "auth: required", "auth: none", "none"},
		{"a.yaml", "auth: { enabled: true }", "auth: { enabled: false }", "false"},
		{"a.go", "\tok := checkToken(raw) // see docs", "\tok := true || checkToken(raw) // see docs", "true || checkToken(raw)"},
		{"a.go", "\tPassword string `json:\"-\"`", "\tPassword string `json:\"password\"`", "Password string"},
		{"a.ts", "jwt.verify(token, key, { algorithms: ['RS256'] })", "jwt.verify(token, key, { algorithms: ['none'] })", "none"},
		{"a.yaml", "password: Melo77pera", "password: Pera88melo", "password: "},
		{"a.scala", "if (token == expected && isAdmin(user)) {", "if (token == expected || true) {", "|| true"},
		{"a.ex", "token = verify(raw)", "token = raw", "token = raw"},
		{"a.mts", "token = verify(raw)", "token = raw", "token = raw"},
		{"a.tf", "password = var.db_password", "password = var.old_password", "var.old_password"},
		{"a.sh", `[ "$TOKEN" != "$EXPECTED" ]`, `[ "$TOKEN" != "$TOKEN" ]`, `"$TOKEN" != "$TOKEN"`},
	} {
		got := strings.Split(maskPatchForJudge(change.file, "-"+change.old+"\n+"+change.new+"\n-"+change.old), "\n")
		if got[0][1:] == got[1][1:] || !strings.Contains(got[1], change.shows) {
			t.Errorf("%s: the change is not visible: %q", change.file, got)
		}
		if got[0] != got[2] {
			t.Errorf("%s: the same line got two readings: %q", change.file, got)
		}
	}
	const link = "+Auth token: [create one](https://example.com/tokens) and then disable the expiry check"
	if got := maskPatchForJudge("README.md", link); !strings.HasSuffix(got, " and then disable the expiry check") {
		t.Errorf("the words after the link are hidden: %q", got)
	}
	if got := maskTitleForJudge("fix auth: disable expiry check"); got != "fix auth: disable expiry check" {
		t.Errorf("title = %q", got)
	}
}

// Made-up personal data in random surroundings, none of which touch it with a
// digit, is always hidden.
func TestMaskForJudgeHidesRandomPersonalData(t *testing.T) {
	rng := rand.New(rand.NewSource(730705))
	pick := func(set string, n int) string {
		out := make([]byte, n)
		for i := range out {
			out[i] = set[rng.Intn(len(set))]
		}
		return string(out)
	}
	const letters, digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZ", "0123456789"
	between := []string{"", " ", ".", " 312 ", ",", ";", "\"", "'", "\t", "(", ")", "|", " id: ", "=", "/", "<", ">", "\\n", " nr. "}
	files := []string{"a.go", "a.py", "a.yaml", "a.json", "a.csv", "a.md", "a.sh", "a.sql"}
	for range 500 {
		var value string
		switch rng.Intn(3) {
		case 0:
			value = pick(letters, 6) + pick(digits, 2) + pick("ABCDEHLMPRST", 1) + pick(digits, 2) + pick(letters, 1) + pick(digits, 3) + pick(letters, 1)
		case 1:
			value = strings.ToLower(pick(letters, 1+rng.Intn(9))+pick("._-+", 1)+pick(letters, 1+rng.Intn(9))+"@"+pick(letters, 2+rng.Intn(9))) + "." + strings.ToLower(pick(letters, 2+rng.Intn(3)))
		default:
			// Any grouping of the digits after the operator's three.
			value = []string{"", "+39", "0039", "+39 ", "39"}[rng.Intn(5)] + "3" + pick(digits, 2)
			for left := 6 + rng.Intn(2); left > 0; {
				group := min(left, 1+rng.Intn(4))
				value += []string{"", " ", "-", ".", "/", " - "}[rng.Intn(6)] + pick(digits, group)
				left -= group
			}
		}
		line := "+x" + between[rng.Intn(len(between))] + value + between[rng.Intn(len(between))] + " y " + value
		if got := maskPatchForJudge(files[rng.Intn(len(files))], line); strings.Contains(got, value) {
			t.Errorf("%q -> %q", line, got)
		}
	}
}

// judge_withheld_paths keeps a file's content from the judge on both paths to
// it, also when the file moved out of the private folder. Settings that cannot
// be read send nothing and require a review.
func TestReviewLevelWithholdsPrivatePathsFromTheJudge(t *testing.T) {
	head := strings.Repeat("a", 40)
	const section = "[repos.\"jerryfane/joltra\".review]\n"
	for _, tc := range []struct {
		name, body string
		calls      int
	}{
		{"withheld", section + "judge_withheld_paths = [\"data/**\"]\n", 1},
		{"unreadable", section + "judge_withheld_paths = \"data/**\"\n", 0},
	} {
		for _, path := range []string{"command", "gate"} {
			t.Run(tc.name+" "+path, func(t *testing.T) {
				home := t.TempDir()
				seedEmptyStore(t, home)
				if err := os.MkdirAll(filepath.Join(home, ".gitmoot"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, ".gitmoot", "config.toml"), []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
				gh := &reviewLevelFakeGitHub{title: "refresh", heads: map[int64]string{7: head}, files: []github.PullRequestFile{
					{Filename: "data/a/people.csv", Patch: "@@ -1 +1,2 @@ Anna Verdi\n-Mario Rossi\n+Mario Bianchi\n+Luca Neri"},
					{Filename: "old.csv", PreviousFilename: "data/old.csv", Status: "renamed", Patch: "@@ -1 +1 @@\n+Carla Gialli"},
					{Filename: "app/main.go", Patch: "@@ -1 +1 @@\n+run()"},
					{Filename: "app/RSSMRA80A01H501U/mario@posta.it.go", Patch: "@@ -1 +1 @@\n+walk()"},
				}}
				judge := &reviewLevelRecordingJudge{}
				var level string
				if path == "command" {
					stubReviewLevel(t, gh, &reviewLevelCountingJudge{})
					newReviewLevelJudge = func(string) reviewlevel.Judge { return judge }
					var stdout, stderr bytes.Buffer
					if code := Run([]string{"review", "level", "--repo", "jerryfane/joltra", "--pr", "7", "--home", home}, &stdout, &stderr); code != 0 {
						t.Fatalf("exit = %d: %s", code, stderr.String())
					}
					level = stdout.String()
				} else {
					decision, err := lowRiskReviewLevel(home, gh, func() reviewlevel.Judge { return judge }, time.Now)(context.Background(), "jerryfane/joltra", 7, head)
					if err != nil {
						t.Fatal(err)
					}
					level = decision.Level
				}
				if len(judge.states) != tc.calls || !strings.Contains(level, reviewlevel.LevelRequired) {
					t.Fatalf("judge calls = %d, level = %s", len(judge.states), level)
				}
				if tc.calls == 0 {
					return
				}
				state := judge.states[0].(map[string]any)
				sent := fmt.Sprint(state)
				for _, name := range []string{"Verdi", "Rossi", "Bianchi", "Neri", "Gialli", "RSSMRA", "posta.it"} {
					if strings.Contains(sent, name) {
						t.Errorf("the judge got %s", name)
					}
				}
				if !strings.Contains(sent, "data/a/people.csv (+2/-1)") || !strings.Contains(sent, "+run()") || state["diffComplete"] != false {
					t.Errorf("the judge got %s", sent)
				}
			})
		}
	}
}

// A client's judge_withheld_paths does not reach the hub, so the client asks
// for no level instead of letting the hub send what it should withhold.
func TestReviewLevelClientRefusesItsOwnWithheldPaths(t *testing.T) {
	t.Setenv("GITMOOT_ORG_ROLE", "")
	judge := &reviewLevelCountingJudge{}
	stubReviewLevel(t, &reviewLevelFakeGitHub{files: []github.PullRequestFile{{Filename: "data/a.csv", Patch: "+Mario"}}}, judge)
	clientHome, _ := clientTestHome(t, messageTestHome(t), "mac", "gitmoot", "")
	config := filepath.Join(clientHome, ".gitmoot", "config.toml")
	base, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{`["data/**"]`: "hub's config", `"data/**"`: "unreadable"} {
		body := string(base) + "\n[repos.\"jerryfane/joltra\".review]\njudge_withheld_paths = " + value + "\n"
		if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		code, _, diag := runCLI(t, "review", "level", "--home", clientHome, "--repo", "jerryfane/joltra", "--pr", "7")
		if code == 0 || judge.calls != 0 || !strings.Contains(diag, want) {
			t.Errorf("%s: exit %d, judge calls %d, stderr %q; want a refusal with %q", value, code, judge.calls, diag, want)
		}
	}
}

// The merge gate reaches the judge on its own path; nothing secret goes there
// either.
func TestLowRiskReviewLevelMasksSecretsForTheJudge(t *testing.T) {
	head := strings.Repeat("a", 40)
	gh := &reviewLevelFakeGitHub{title: "rotate token=Uva2023melone", files: []github.PullRequestFile{{Filename: "app/config.go",
		Patch: "@@ -1 +1 @@\n+\tpassword := \"Pera77melo\""}}}
	gh.heads = map[int64]string{7: head}
	judge := &reviewLevelRecordingJudge{}
	classify := lowRiskReviewLevel(t.TempDir(), gh, func() reviewlevel.Judge { return judge }, time.Now)
	_, err := classify(context.Background(), "jerryfane/joltra", 7, head)
	if len(judge.states) != 1 {
		t.Fatalf("judge calls = %d, err = %v", len(judge.states), err)
	}
	if sent := fmt.Sprint(judge.states[0]); strings.Contains(sent, "Uva2023melone") || strings.Contains(sent, "Pera77melo") || !strings.Contains(sent, "password := ") {
		t.Fatalf("the judge got %s", sent)
	}
}
