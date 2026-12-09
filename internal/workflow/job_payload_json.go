package workflow

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
)

type jobPayloadJSON JobPayload

var jobPayloadKnownJSONFields = func() map[string]struct{} {
	fields := make(map[string]struct{})
	typ := reflect.TypeOf(JobPayload{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if name == "" {
			name = field.Name
		}
		if name != "-" {
			fields[name] = struct{}{}
		}
	}
	return fields
}()

// ExecBackendOverride returns the job-scoped selector and whether the payload
// explicitly supplied it. Presence is separate from value so `"exec_backend":""`
// cannot be mistaken for the absent-key local default.
func (p JobPayload) ExecBackendOverride() (string, bool) {
	return p.ExecBackend, p.execBackendPresent || p.ExecBackend != ""
}

// ClearExecBackendOverride removes the job-scoped selector and its remote
// provider, template and router preference, so the job falls back to the
// default (local) backend.
func (p *JobPayload) ClearExecBackendOverride() {
	p.ExecBackend = ""
	p.ExecProvider = ""
	p.ExecTemplate = ""
	p.ExecRouterPrefer = ""
	p.ExecProviderDefaulted = false
	p.execBackendPresent = false
}

// UnmarshalJSON retains unknown members so a newer payload can pass through an
// older daemon without losing fields that daemon does not understand. Its typed
// pass IS DecodeJobPayloadForDisplay, so the two agree on every field and
// error by construction (#2946).
func (p *JobPayload) UnmarshalJSON(data []byte) error {
	decoded, err := DecodeJobPayloadForDisplay(data)
	if err != nil {
		return err
	}
	*p = decoded

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	if envelope == nil {
		return nil
	}
	_, p.execBackendPresent = envelope["exec_backend"]
	for name := range jobPayloadKnownJSONFields {
		delete(envelope, name)
	}
	if len(envelope) != 0 {
		p.unknownJSONFields = envelope
	}
	return nil
}

// DecodeJobPayloadForDisplay decodes the known members only; it is the typed
// pass of UnmarshalJSON. It skips the second parse that UnmarshalJSON spends
// on retaining unknown members and on exec_backend presence, which roughly
// halves the cost of listing every job (#2914).
// The result is READ-ONLY: re-marshalling it would drop the unknown members,
// and ExecBackendOverride cannot tell an explicit empty selector from none.
func DecodeJobPayloadForDisplay(data []byte) (JobPayload, error) {
	var decoded jobPayloadJSON
	if err := json.Unmarshal(data, &decoded); err != nil {
		return JobPayload{}, err
	}
	return JobPayload(decoded), nil
}

// MarshalJSON appends retained unknown members to the normal struct encoding.
// Payloads without unknown fields use the alias bytes verbatim, preserving the
// established field order and byte-for-byte serialization.
func (p JobPayload) MarshalJSON() ([]byte, error) {
	extra := make(map[string]json.RawMessage, len(p.unknownJSONFields)+2)
	if len(p.announcedResult) != 0 && p.Result != nil && p.Result == p.announcedFor &&
		p.Result.Decision == HistoricalFanOutDecision {
		// The decoded historical announcement is being written back
		// unchanged: keep the recorded object byte for byte, marks included
		// (see DecodeJobPayload).
		p.Result = nil
		extra["result"] = p.announcedResult
	}
	encoded, err := json.Marshal(jobPayloadJSON(p))
	if err != nil {
		return nil, err
	}

	for name, value := range p.unknownJSONFields {
		extra[name] = value
	}
	if p.execBackendPresent && p.ExecBackend == "" {
		extra["exec_backend"] = json.RawMessage(`""`)
	}
	if len(extra) == 0 {
		return encoded, nil
	}

	keys := make([]string, 0, len(extra))
	for name := range extra {
		keys = append(keys, name)
	}
	sort.Strings(keys)

	out := append([]byte(nil), encoded[:len(encoded)-1]...)
	needComma := len(encoded) > 2
	for _, name := range keys {
		if needComma {
			out = append(out, ',')
		}
		needComma = true
		encodedName, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		out = append(out, encodedName...)
		out = append(out, ':')
		value := extra[name]
		if len(value) == 0 {
			value = json.RawMessage("null")
		}
		out = append(out, value...)
	}
	out = append(out, '}')
	return out, nil
}
