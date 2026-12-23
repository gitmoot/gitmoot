package cli

import (
	"context"
	"encoding/base64"
	"fmt"
	"math/rand"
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
