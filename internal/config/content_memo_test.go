package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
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

// #2913: a load error can hold mutable values, so a caller editing one must
// not change what the next load of the same bytes reports.
func TestContentMemoDoesNotShareLoadErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeMemoTestConfig(t, path, "[daemon]\nworkers = many\n")
	_, err := LoadDaemonRuntimeConfig(Paths{ConfigFile: path})
	var numErr *strconv.NumError
	if !errors.As(err, &numErr) {
		t.Fatalf("want a *strconv.NumError for workers = many, got %v", err)
	}
	numErr.Num = "caller-edited"
	_, again := LoadDaemonRuntimeConfig(Paths{ConfigFile: path})
	var againNum *strconv.NumError
	if !errors.As(again, &againNum) || againNum.Num != "many" {
		t.Fatalf("a caller's edit to the load error reached the next load: %v (%+v)", again, againNum)
	}
}

// #2913: LoadDaemonRuntimeConfig shares one parse between callers without a
// copy, which is safe only while every field is a plain value. A field that
// can alias must come with a real clone.
func TestDaemonRuntimeConfigHoldsOnlyValues(t *testing.T) {
	typ := reflect.TypeOf(DaemonRuntimeConfig{})
	for i := 0; i < typ.NumField(); i++ {
		switch field := typ.Field(i); field.Type.Kind() {
		case reflect.Bool, reflect.Int, reflect.Int64, reflect.String:
		default:
			t.Errorf("DaemonRuntimeConfig.%s (%s) may alias between memo callers: give daemonRuntimeMemo a clone that copies it, then allow its kind here", field.Name, field.Type)
		}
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

// #2913: LoadReviewConfig parses an unchanged file's TOML once, yet an edit applies
// on the next load, a caller's edits to a returned config reach no other
// caller, and the checks route is still validated on every load, because its
// provider's API key file can go bad while config.toml stays the same.
func TestReviewConfigMemoFollowsEditsIsolatesCallersAndRevalidatesRoutes(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "e2b.key")
	writeMemoTestConfig(t, key, "e2b-test-key-0123456789")
	paths := Paths{ConfigFile: filepath.Join(dir, "config.toml")}
	// backend = "remote" makes [remote_exec] validation read the key file.
	writeMemoTestConfig(t, paths.ConfigFile, "[remote_exec]\nbackend = \"remote\"\ne2b_api_key_file = \""+key+"\"\ne2b_template = \"base\"\n\n"+
		"[review]\nhigh_risk_paths = [\"a/**\"]\n\n[repos.\"o/ok\".review]\nchecks_backend = \"remote\"\nchecks_template = \"t\"\n"+
		"checks_upload = \"merged-tree\"\nchecks_upload_exclude = [\"x/**\"]\n")

	first, err := LoadReviewConfig(paths)
	if err != nil {
		t.Fatalf("LoadReviewConfig() error = %v", err)
	}
	if _, err := first.ChecksRoute("o/ok"); err != nil || len(first.Global.HighRiskPaths) != 1 {
		t.Fatalf("first load: route err %v, high_risk_paths %q", err, first.Global.HighRiskPaths)
	}
	route, _ := first.ChecksRoute("o/ok")
	if len(route.UploadExclude) != 1 {
		t.Fatalf("first load: upload exclude %q", route.UploadExclude)
	}
	route.UploadExclude[0] = "mutated/**"
	if again, _ := LoadReviewConfig(paths); again.repos["o/ok"].checks.UploadExclude[0] != "x/**" {
		t.Fatalf("a caller's route edit reached the next load: upload exclude %q", again.repos["o/ok"].checks.UploadExclude)
	}
	first.Global.HighRiskPaths[0] = "mutated/**"
	first.repos["o/ok"] = reviewPolicyOverride{}
	if again, err := LoadReviewConfig(paths); err != nil || again.Global.HighRiskPaths[0] != "a/**" || again.repos["o/ok"].checks.isZero() {
		t.Fatalf("a caller's edit reached the next load: high_risk_paths %q, route %+v, err %v", again.Global.HighRiskPaths, again.repos["o/ok"].checks, err)
	}

	// The key file is read during route validation; config.toml is unchanged.
	remote, err := LoadRemoteExecConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(remote.E2BAPIKeyFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := LoadReviewConfig(paths); err != nil {
		t.Fatalf("a route error must stay per repository, got load error %v", err)
	} else if _, err := cfg.ChecksRoute("o/ok"); err == nil {
		t.Fatal("a bad API key file left the cached checks route valid")
	}

	writeMemoTestConfig(t, paths.ConfigFile, "[review]\nhigh_risk_paths = [\"b/**\"]\n")
	if edited, err := LoadReviewConfig(paths); err != nil || len(edited.Global.HighRiskPaths) != 1 || edited.Global.HighRiskPaths[0] != "b/**" {
		t.Fatalf("edit not applied: high_risk_paths %q, err %v", edited.Global.HighRiskPaths, err)
	}

	// A load error is a tree whose children a caller can replace; that must
	// not change what the next load of the same bytes reports.
	writeMemoTestConfig(t, paths.ConfigFile, "[review]\nblocking_severity = \"bogus\"\n")
	_, err = LoadReviewConfig(paths)
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) == 0 {
		t.Fatalf("want a joined load error for a bad blocking_severity, got %v", err)
	}
	joined.Unwrap()[0] = errors.New("caller-replaced")
	if _, again := LoadReviewConfig(paths); again == nil || strings.Contains(again.Error(), "caller-replaced") {
		t.Fatalf("a caller's edit to the load error reached the next load: %v", again)
	}
}

// #2913: concurrent loads of one unchanged file share its TOML document, and
// walking it must not write to it: tomledit's own Scan builds each key in the
// shared heading's spare capacity, so two loads scanning at once read each
// other's key segments and lose globs or the carry opt-in.
func TestConcurrentReviewLoadsShareTheTOMLDocumentSafely(t *testing.T) {
	const repos = 24
	var body strings.Builder
	for i := range repos {
		fmt.Fprintf(&body, "[repos.\"owner/repo-%02d\".review]\nbackground_paths = [\"docs-%02d/**\"]\ncarry_approval_across_base_merge = true\n\n", i, i)
	}
	paths := writeReviewConfig(t, body.String())
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for range 16 {
		wg.Go(func() {
			for range 40 {
				for i := range repos {
					repo := fmt.Sprintf("owner/repo-%02d", i)
					cfg, err := LoadReviewConfig(paths)
					if err != nil {
						select {
						case failures <- fmt.Sprintf("%s: load err %v", repo, err):
						default:
						}
						return
					}
					background, err := cfg.ReviewBackgroundPaths(repo)
					if err != nil || len(background) != 1 || background[0] != fmt.Sprintf("docs-%02d/**", i) {
						select {
						case failures <- fmt.Sprintf("%s: background_paths %q, err %v", repo, background, err):
						default:
						}
						return
					}
					if !cfg.CarryApprovalAcrossBaseMerge(repo) {
						select {
						case failures <- fmt.Sprintf("%s: carry lost", repo):
						default:
						}
						return
					}
				}
			}
		})
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
}
