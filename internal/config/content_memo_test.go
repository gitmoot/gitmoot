package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeMemoTestConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

// The daemon reloads these sections every tick; the memo must never serve a
// stale parse after an edit, nor let one caller's mutation reach another.
func TestRemoteExecConfigMemoFollowsEditsAndIsolatesCallers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	paths := Paths{ConfigFile: path}
	sandboxes := "[remote_exec.sandboxd]\napi_key_file = \"/k\"\ntemplate = \"t\"\nbase_url = \"https://sandboxd.example:8443\"\nenvd_base_url = \"https://sandboxd.example:8443\"\nmax_concurrent = 2\n\n" + strings.Replace(anySandboxSection, `"KEY"`, `"/k"`, 1)
	writeMemoTestConfig(t, path, "[remote_exec]\nlocal_uid = 1000\nlocal_gid = 1000\n\n"+sandboxes)

	first, err := LoadRemoteExecConfig(paths)
	if err != nil {
		t.Fatalf("LoadRemoteExecConfig() error = %v", err)
	}
	if first.LocalUID == nil || first.SandboxdProviders["sandboxd"] == nil || first.AnySandbox == nil {
		t.Fatalf("first load = %+v, want uid, sandboxd provider and anysandbox", first)
	}
	*first.LocalUID = 1
	first.SandboxdProviders["sandboxd"].MaxConcurrent = 99
	first.SandboxdProviders["other"] = &SandboxdProviderConfig{}
	first.AnySandbox.Domain = "mutated"

	second, err := LoadRemoteExecConfig(paths)
	if err != nil {
		t.Fatalf("LoadRemoteExecConfig(second) error = %v", err)
	}
	if *second.LocalUID != 1000 || second.SandboxdProviders["sandboxd"].MaxConcurrent != 2 || len(second.SandboxdProviders) != 1 || second.AnySandbox.Domain != "anysandbox.app" {
		t.Fatalf("second load saw the first caller's mutation: uid=%d providers=%+v anysandbox=%+v", *second.LocalUID, second.SandboxdProviders, second.AnySandbox)
	}

	// Same length, one byte different: must parse afresh.
	writeMemoTestConfig(t, path, "[remote_exec]\nlocal_uid = 1001\nlocal_gid = 1000\n\n"+sandboxes)
	third, err := LoadRemoteExecConfig(paths)
	if err != nil {
		t.Fatalf("LoadRemoteExecConfig(third) error = %v", err)
	}
	if *third.LocalUID != 1001 {
		t.Fatalf("after edit uid = %d, want 1001", *third.LocalUID)
	}

	writeMemoTestConfig(t, path, "[remote_exec]\nlocal_uid = nope\n")
	for i := 0; i < 2; i++ {
		if _, err := LoadRemoteExecConfig(paths); err == nil {
			t.Fatalf("load %d of an invalid config: error = nil", i)
		}
	}
}

func TestRepoConcurrencyMemoFollowsEditsAndIsolatesCallers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	paths := Paths{ConfigFile: path}
	writeMemoTestConfig(t, path, "[repos.\"o/r\"]\nmax_parallel = 2\n")

	first, err := LoadRepoConcurrency(paths)
	if err != nil || len(first) != 1 {
		t.Fatalf("LoadRepoConcurrency() = %+v, %v", first, err)
	}
	first[0].MaxParallel = 9

	second, err := LoadRepoConcurrency(paths)
	if err != nil || len(second) != 1 || second[0].MaxParallel != 2 {
		t.Fatalf("second load = %+v, %v; want max_parallel 2", second, err)
	}

	writeMemoTestConfig(t, path, "[repos.\"o/r\"]\nmax_parallel = 3\n")
	third, err := LoadRepoConcurrency(paths)
	if err != nil || len(third) != 1 || third[0].MaxParallel != 3 {
		t.Fatalf("after edit = %+v, %v; want max_parallel 3", third, err)
	}
}

// Validation reads the API key file, which changes independently of
// config.toml: fixing its mode, or creating it, must take effect on the next
// load of an unchanged config, as it did before the memo.
func TestRemoteExecConfigMemoRevalidatesKeyFileEachLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	paths := Paths{ConfigFile: path}
	keyFile := filepath.Join(dir, "e2b-api-key")
	writeMemoTestConfig(t, path, fmt.Sprintf("[remote_exec]\nbackend = \"remote\"\ne2b_api_key_file = %q\ne2b_template = \"template-test\"\ne2b_omp_template = \"omp-template-test\"\ne2b_base_url = \"https://control.example\"\ne2b_domain = \"sandboxes.example\"\ncredential_gateway_listen = \"127.0.0.1:8443\"\ncredential_gateway_url = \"https://broker.example:8443\"\n", keyFile))

	if _, err := LoadRemoteExecConfig(paths); err == nil {
		t.Fatal("load with the key file missing: error = nil")
	}
	if err := os.WriteFile(keyFile, []byte("api-key-GITMOOT-IMPL\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRemoteExecConfig(paths); err == nil || !strings.Contains(err.Error(), "permissions") {
		t.Fatalf("load with a group-readable key file: error = %v, want a permissions refusal", err)
	}
	if err := os.Chmod(keyFile, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRemoteExecConfig(paths)
	if err != nil || cfg.Backend != "remote" {
		t.Fatalf("load after fixing the key file = %q, %v; want backend remote", cfg.Backend, err)
	}
}

// clone copies the mutable fields by name. A field added later that can alias
// (pointer, map, slice, interface, func, chan) would be shared between callers
// through the memo; this fails until clone handles it and the field is listed.
func TestRemoteExecConfigCloneCoversEveryAliasingField(t *testing.T) {
	handled := map[string]bool{
		"RemoteExecConfig.LocalUID":          true,
		"RemoteExecConfig.LocalGID":          true,
		"RemoteExecConfig.SandboxdProviders": true,
		"RemoteExecConfig.AnySandbox":        true,
	}
	var walk func(reflect.Type)
	seen := map[reflect.Type]bool{}
	walk = func(typ reflect.Type) {
		if seen[typ] {
			return
		}
		seen[typ] = true
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			name := typ.Name() + "." + field.Name
			switch field.Type.Kind() {
			case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan:
				if !handled[name] {
					t.Errorf("%s (%s) can alias between memo callers: copy it in RemoteExecConfig.clone and list it here", name, field.Type)
				}
				if field.Type.Kind() == reflect.Interface || field.Type.Kind() == reflect.Func {
					continue
				}
				elem := field.Type.Elem()
				if field.Type.Kind() == reflect.Map && elem.Kind() == reflect.Pointer {
					elem = elem.Elem()
				}
				if elem.Kind() == reflect.Struct {
					walk(elem)
				}
			case reflect.Struct:
				walk(field.Type)
			}
		}
	}
	walk(reflect.TypeOf(RemoteExecConfig{}))
}
