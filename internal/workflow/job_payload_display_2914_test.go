package workflow

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// #2914: run list decodes every payload through DecodeJobPayloadForDisplay,
// which must agree with UnmarshalJSON on success, on failure, and on every
// exported field. The payloads are generated from JobPayload's own fields, so
// a field added later is covered without editing this test.
func TestDecodeJobPayloadForDisplayMatchesUnmarshalJSON2914(t *testing.T) {
	type member struct {
		name  string
		valid string // a value of the field's own type
		wrong string // a value of some other JSON type
	}
	var members []member
	typ := reflect.TypeOf(JobPayload{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		zero, err := json.Marshal(reflect.New(field.Type).Elem().Interface())
		if err != nil {
			t.Fatalf("marshal zero %s: %v", field.Name, err)
		}
		wrong := `"not-this-type"`
		if field.Type.Kind() == reflect.String {
			wrong = `{"nested":[1,2]}`
		}
		members = append(members, member{name: name, valid: string(zero), wrong: wrong})
	}
	rng := rand.New(rand.NewSource(2914))
	strs := []string{`"owner/repo"`, `"Owner/Repo"`, `"\u0077ide"`, `""`, `"a\"b\\c"`, `"/w/x"`}
	for run := 0; run < 400; run++ {
		var parts []string
		for _, m := range members {
			if rng.Intn(3) != 0 {
				continue
			}
			key := m.name
			if rng.Intn(10) == 0 {
				key = strings.ToUpper(key) // encoding/json matches keys case-insensitively
			}
			value := m.valid
			switch {
			case rng.Intn(25) == 0:
				value = m.wrong
			case m.valid == `""`:
				value = strs[rng.Intn(len(strs))]
			case m.valid == "0":
				value = fmt.Sprint(rng.Intn(5000) - 10)
			case m.valid == "false" && rng.Intn(2) == 0:
				value = "true"
			}
			parts = append(parts, fmt.Sprintf("%q:%s", key, value))
			if rng.Intn(20) == 0 { // duplicate key: the last one wins
				parts = append(parts, fmt.Sprintf("%q:%s", m.name, m.valid))
			}
		}
		if rng.Intn(4) == 0 {
			parts = append(parts, `"future_member":{"kept":["by","UnmarshalJSON"]}`)
		}
		if rng.Intn(6) == 0 {
			parts = append(parts, `"exec_backend":""`)
		}
		rng.Shuffle(len(parts), func(i, j int) { parts[i], parts[j] = parts[j], parts[i] })
		doc := "{" + strings.Join(parts, ",") + "}"
		switch rng.Intn(30) {
		case 0:
			doc = doc[:len(doc)/2] // truncated
		case 1:
			doc = "[" + doc + "]"
		case 2:
			doc = "null"
		}
		var full JobPayload
		fullErr := json.Unmarshal([]byte(doc), &full)
		display, displayErr := DecodeJobPayloadForDisplay([]byte(doc))
		if (fullErr == nil) != (displayErr == nil) {
			t.Fatalf("run %d: UnmarshalJSON err %v, display err %v\n%s", run, fullErr, displayErr, doc)
		}
		if fullErr != nil {
			continue
		}
		// The display decoder deliberately drops what only a rewrite needs.
		full.execBackendPresent = false
		full.unknownJSONFields = nil
		if !reflect.DeepEqual(full, display) {
			t.Fatalf("run %d: fields differ\nfull    %+v\ndisplay %+v\n%s", run, full, display, doc)
		}
	}
}
