package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

// dedicatedSetterKeys are config keys with no generic validate*Change case
// because a dedicated tray.Settings method owns them: the value is
// structured (a list of pairs), not a scalar or a string list.
var dedicatedSetterKeys = map[string]string{
	"pathMappings":                        "SetPathMappings",
	"integrations.resolvedb.pathRewrites": "SetIntegrationRewrites",
	// Picked from the handshake's Tier-0 locations (#407).
	"offline.tier0ContainerRoot": "SetTier0Location",
}

// settingsAllowlist is the short list of config keys the Settings window
// does not edit yet, each with the reason. Keep it short: a key belongs
// here only while a tracked issue owns its setter. A stale entry (a key
// that has since gained a setter) is not an error, so sibling issues can
// land in any order.
var settingsAllowlist = map[string]string{
	// Retired from the Settings window on purpose (#515): files resolve via
	// the import queue and content hash. The key stays as a config-file-only
	// fallback for existing setups, so it will never gain a setter.
	"integrations.nodeIndexPath": "deprecated, config-file-only fallback; no UI field (#515)",
	// Its Settings window field is #717.
	"integrations.resolvedb.includeLocal": "setter tracked in #717",
}

// yamlLeafKeys walks t's yaml-tagged fields, recursing into nested structs,
// and returns every leaf key in dotted form with its Go type. A slice of
// structs is a leaf (it is set as a whole, e.g. pathMappings).
func yamlLeafKeys(t reflect.Type, prefix string) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "" || name == "-" {
			continue
		}
		key := name
		if prefix != "" {
			key = prefix + "." + name
		}
		if f.Type.Kind() == reflect.Struct {
			for k, v := range yamlLeafKeys(f.Type, key) {
				out[k] = v
			}
			continue
		}
		out[key] = f.Type
	}
	return out
}

// settableByValidators reports whether one of configSettings'
// validate*Change functions recognises key for a value of type typ. Only
// errNotSettableKey counts as "not recognised": a known key rejecting the
// probe's zero value (agentId must not be empty) is still settable.
func settableByValidators(s *configSettings, key string, typ reflect.Type) bool {
	known := func(err error) bool { return !errors.Is(err, errNotSettableKey) }
	// A pointer key (offline.queueEnabled's *bool: unset differs from
	// false) is set through the setter for its element type.
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Bool:
		return known(s.validateBoolChange(key, false))
	case reflect.Int, reflect.Int64:
		return known(s.validateIntChange(key, 0))
	case reflect.String:
		return known(s.validateStringChange(key, ""))
	case reflect.Slice:
		if typ.Elem().Kind() == reflect.String {
			return known(s.validateStringSliceChange(key, nil)) || known(s.validateStringChange(key, ""))
		}
	}
	return false
}

// uncoveredKeys returns the yaml keys of t that no setter accepts and the
// allowlist doesn't name, sorted.
func uncoveredKeys(s *configSettings, t reflect.Type) []string {
	var missing []string
	for key, typ := range yamlLeafKeys(t, "") {
		if _, ok := dedicatedSetterKeys[key]; ok {
			continue
		}
		if _, ok := settingsAllowlist[key]; ok {
			continue
		}
		if !settableByValidators(s, key, typ) {
			missing = append(missing, key)
		}
	}
	slices.Sort(missing)
	return missing
}

// TestEveryConfigKeyIsSettable is the drift guard for issue #408: every
// yaml key of config.Config (nested structs included, found by reflection,
// so a new field is picked up without touching this test) must be
// accepted by a validate*Change function or a dedicated setter, or be on
// settingsAllowlist with a reason. Add the setter (and a Settings window
// field) with the new key, or allowlist it against a tracked issue.
func TestEveryConfigKeyIsSettable(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	if missing := uncoveredKeys(s, reflect.TypeFor[config.Config]()); len(missing) > 0 {
		t.Errorf("config keys with no setter and no allowlist entry: %v", missing)
	}
}

// TestDriftGuardFlagsUnknownKeys proves the guard isn't vacuous: a struct
// with the same shape as config.Config plus new keys (nested, top-level,
// and a *bool like offline.queueEnabled) reports exactly those.
func TestDriftGuardFlagsUnknownKeys(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)

	type fakeIngest struct {
		PollIntervalSecs int    `yaml:"pollIntervalSecs"`
		NewKnob          int    `yaml:"newKnob"`
		ExiftoolPath     string `yaml:"exiftoolPath,omitempty"`
		Ignored          string `yaml:"-"`
	}
	type fakeConfig struct {
		AgentID  string                      `yaml:"agentId"`
		Ingest   fakeIngest                  `yaml:"ingest"`
		BrandNew bool                        `yaml:"brandNew"`
		NewFlag  *bool                       `yaml:"newFlag"`
		Mappings []struct{}                  `yaml:"pathMappings"`
		Rewrites []config.ResolvePathRewrite `yaml:"strayRewrites"`
	}

	got := uncoveredKeys(s, reflect.TypeFor[fakeConfig]())
	want := []string{"brandNew", "ingest.newKnob", "newFlag", "strayRewrites"}
	if !slices.Equal(got, want) {
		t.Errorf("uncoveredKeys = %v, want %v", got, want)
	}
}

// executableForTest writes a file exec.LookPath accepts as an executable.
func executableForTest(t *testing.T) string {
	t.Helper()
	name := "exiftool-test"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestAdvancedKeysPersist: each issue #408 key set through its setter is
// written to config.yaml and visible in the reloaded Snapshot.
func TestAdvancedKeysPersist(t *testing.T) {
	path, _, runner := settingsTestFixture(t)
	// offline.queueDbPath is refused without a Tier-0 root (reload's own
	// rule); set one first, the way a hand-edit would.
	if err := config.Patch(path, map[string]any{"offline.tier0ContainerRoot": "/storage/staging/ws"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newConfigSettings(path, cfg, runner)
	exiftool := executableForTest(t)
	queueDB := filepath.Join(t.TempDir(), "queue.db")
	statusAddr := freeLoopbackAddr(t)

	steps := []struct {
		name string
		set  func() error
	}{
		{"ingest.pollIntervalSecs", func() error { return s.SetInt("ingest.pollIntervalSecs", 7) }},
		{"ingest.settleSecs", func() error { return s.SetInt("ingest.settleSecs", 0) }},
		{"ingest.preflightTimeoutSecs", func() error { return s.SetInt("ingest.preflightTimeoutSecs", -1) }},
		{"ingest.resumableUploadMinBytes", func() error { return s.SetInt("ingest.resumableUploadMinBytes", 1048576) }},
		{"ingest.exiftoolPath", func() error { return s.SetString("ingest.exiftoolPath", exiftool) }},
		{"ingest.autoImportPaths", func() error {
			return s.SetStringSlice("ingest.autoImportPaths", []string{"/Volumes/CARD", "EOS_DIGITAL"})
		}},
		{"strictConfigPermissions", func() error { return s.SetBool("strictConfigPermissions", true) }},
		{"offline.queueEnabled", func() error { return s.SetBool("offline.queueEnabled", false) }},
		{"offline.queueDbPath", func() error { return s.SetString("offline.queueDbPath", queueDB) }},
		{"offline.drainIntervalSecs", func() error { return s.SetInt("offline.drainIntervalSecs", 9) }},
		{"prune.minAgeHours", func() error { return s.SetInt("prune.minAgeHours", 48) }},
		{"prune.intervalMinutes", func() error { return s.SetInt("prune.intervalMinutes", 15) }},
		{"prune.enabled", func() error { return s.SetBool("prune.enabled", true) }},
		{"selfUpdate.repo", func() error { return s.SetString("selfUpdate.repo", "example-org/branchdam-agent.fork") }},
		{"tray.statusAddr", func() error { return s.SetString("tray.statusAddr", statusAddr) }},
	}
	for _, st := range steps {
		if err := st.set(); err != nil {
			t.Fatalf("set %s: %v", st.name, err)
		}
	}

	onDisk, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load after saves: %v", err)
	}
	if onDisk.Ingest.PollIntervalSecs != 7 ||
		onDisk.Ingest.SettleSecs == nil || *onDisk.Ingest.SettleSecs != 0 ||
		onDisk.Ingest.PreflightTimeoutSecs != -1 ||
		onDisk.Ingest.ResumableUploadMinBytes != 1048576 ||
		onDisk.Ingest.ExiftoolPath != exiftool ||
		!slices.Equal(onDisk.Ingest.AutoImportPaths, []string{"/Volumes/CARD", "EOS_DIGITAL"}) ||
		!onDisk.StrictConfigPermissions ||
		onDisk.Offline.QueueEnabled == nil || *onDisk.Offline.QueueEnabled ||
		onDisk.Offline.QueueDBPath != queueDB ||
		onDisk.Offline.DrainIntervalSecs != 9 ||
		onDisk.Prune.MinAgeHours != 48 ||
		onDisk.Prune.IntervalMinutes != 15 ||
		!onDisk.Prune.Enabled ||
		onDisk.SelfUpdate.Repo != "example-org/branchdam-agent.fork" ||
		onDisk.Tray.StatusAddr != statusAddr {
		t.Errorf("config.yaml after saves = %+v", onDisk)
	}

	sv := s.Snapshot()
	if sv.PollIntervalSecs != 7 || sv.SettleSecs != 0 || sv.PreflightTimeoutSecs != -1 || sv.ResumableUploadMinBytes != 1048576 ||
		sv.ExiftoolPath != exiftool || len(sv.AutoImportPaths) != 2 || !sv.StrictConfigPermissions ||
		sv.OfflineQueueEnabled || sv.QueueDBPath != queueDB || !sv.Tier0ContainerRootSet || sv.DrainIntervalSecs != 9 ||
		!sv.PruneEnabled || sv.PruneMinAgeHours != 48 || sv.PruneMinAgeHoursEffective != 48 ||
		sv.PruneIntervalMinutes != 15 || sv.SelfUpdateRepo != "example-org/branchdam-agent.fork" ||
		sv.StatusAddr != statusAddr {
		t.Errorf("Snapshot after saves = %+v", sv)
	}

	// Each restart-only key reports itself, so the window says
	// "takes effect after the agent restarts".
	for _, k := range []string{"tray.statusAddr", "offline.queueEnabled", "offline.drainIntervalSecs", "prune.enabled", "prune.intervalMinutes", "selfUpdate.repo"} {
		if !slices.Contains(sv.RestartRequiredKeys, k) {
			t.Errorf("RestartRequiredKeys = %v, missing %s", sv.RestartRequiredKeys, k)
		}
	}
}

// freeLoopbackAddr returns a 127.0.0.1 address with a port that was free a
// moment ago.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// TestAdvancedKeysRejectBadValues: each bad value named in issue #408's
// scope is rejected before config.Patch, so config.yaml is untouched.
func TestAdvancedKeysRejectBadValues(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A port something else holds: the tray couldn't bind it on restart.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = busy.Close() })

	cases := []struct {
		name string
		set  func() error
	}{
		{"statusAddr non-loopback IP", func() error { return s.SetString("tray.statusAddr", "0.0.0.0:38080") }},
		{"statusAddr LAN IP", func() error { return s.SetString("tray.statusAddr", "192.168.1.10:38080") }},
		{"statusAddr hostname", func() error { return s.SetString("tray.statusAddr", "example.com:38080") }},
		{"statusAddr empty host", func() error { return s.SetString("tray.statusAddr", ":38080") }},
		{"statusAddr no port", func() error { return s.SetString("tray.statusAddr", "127.0.0.1") }},
		{"statusAddr bad port", func() error { return s.SetString("tray.statusAddr", "127.0.0.1:99999") }},
		{"statusAddr port in use", func() error { return s.SetString("tray.statusAddr", busy.Addr().String()) }},
		{"repo no slash", func() error { return s.SetString("selfUpdate.repo", "branchdam-agent") }},
		{"repo extra segment", func() error { return s.SetString("selfUpdate.repo", "a/b/c") }},
		{"repo bad chars", func() error { return s.SetString("selfUpdate.repo", "own er/name") }},
		{"exiftoolPath missing", func() error {
			return s.SetString("ingest.exiftoolPath", filepath.Join(t.TempDir(), "no-such-exiftool"))
		}},
		{"exiftoolPath directory", func() error { return s.SetString("ingest.exiftoolPath", t.TempDir()) }},
		{"queueDbPath without tier0", func() error { return s.SetString("offline.queueDbPath", "/tmp/queue.db") }},
		{"pollIntervalSecs negative", func() error { return s.SetInt("ingest.pollIntervalSecs", -1) }},
		{"settleSecs negative", func() error { return s.SetInt("ingest.settleSecs", -1) }},
		{"drainIntervalSecs negative", func() error { return s.SetInt("offline.drainIntervalSecs", -1) }},
		{"minAgeHours negative", func() error { return s.SetInt("prune.minAgeHours", -1) }},
		{"intervalMinutes negative", func() error { return s.SetInt("prune.intervalMinutes", -5) }},
		{"preflightTimeoutSecs below -1", func() error { return s.SetInt("ingest.preflightTimeoutSecs", -2) }},
		{"resumableUploadMinBytes below -1", func() error { return s.SetInt("ingest.resumableUploadMinBytes", -2) }},
		{"autoImportPaths placeholder", func() error {
			return s.SetStringSlice("ingest.autoImportPaths", []string{"${NO_SUCH_VAR_FOR_TEST}"})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.set(); err == nil {
				t.Fatal("accepted, want rejected")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Errorf("config.yaml changed by a rejected save:\n%s", after)
			}
		})
	}
}

// TestAdvancedKeysAcceptDefaultsAndLoopbackForms: empty resets to the
// default, and every loopback spelling the scope names is accepted.
func TestAdvancedKeysAcceptDefaultsAndLoopbackForms(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)
	// Syntax only here: not every host has 127.10.0.1 or ::1 to bind.
	origProbe := statusAddrProbe
	statusAddrProbe = func(string) error { return nil }
	t.Cleanup(func() { statusAddrProbe = origProbe })

	for _, addr := range []string{"127.0.0.1:38081", "127.10.0.1:38081", "[::1]:38081", "localhost:38081", "LOCALHOST:38081", ""} {
		if err := s.validateStringChange("tray.statusAddr", addr); err != nil {
			t.Errorf("tray.statusAddr %q rejected: %v", addr, err)
		}
	}
	for _, repo := range []string{"s3ntin3l8/branchdam-agent", "a.b_c-d/e.f_g-h", ""} {
		if err := s.validateStringChange("selfUpdate.repo", repo); err != nil {
			t.Errorf("selfUpdate.repo %q rejected: %v", repo, err)
		}
	}
	if err := s.validateStringChange("ingest.exiftoolPath", ""); err != nil {
		t.Errorf("empty ingest.exiftoolPath rejected: %v", err)
	}
	for _, key := range []string{"ingest.preflightTimeoutSecs", "ingest.resumableUploadMinBytes"} {
		for _, v := range []int{-1, 0, 5} {
			if err := s.validateIntChange(key, v); err != nil {
				t.Errorf("%s = %d rejected: %v", key, v, err)
			}
		}
	}
}

// TestSnapshotPruneMinAgeHoursEffectiveDefault: an unset minAgeHours
// reports the 24h prune.Pass actually applies -- the value the window's
// "turn prune on" confirmation states.
func TestSnapshotPruneMinAgeHoursEffectiveDefault(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	sv := newConfigSettings(path, cfg, runner).Snapshot()
	if sv.PruneMinAgeHours != 0 || sv.PruneMinAgeHoursEffective != 24 {
		t.Errorf("PruneMinAgeHours = %d, PruneMinAgeHoursEffective = %d, want 0 and 24", sv.PruneMinAgeHours, sv.PruneMinAgeHoursEffective)
	}
}

// TestResolveScriptsDirSetString: an existing directory (or empty, meaning
// auto-detect) is persisted; a missing path or a file is rejected and
// config.yaml is left byte-for-byte unchanged (#410).
func TestResolveScriptsDirSetString(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)
	dir := t.TempDir()
	file := filepath.Join(dir, "a-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{filepath.Join(dir, "missing"), file, "Scripts/Utility", dir + "/../x"} {
		if err := s.SetString("integrations.resolve.scriptsDir", bad); err == nil {
			t.Errorf("SetString(%q) accepted, want an error", bad)
		}
	}
	if os.Getuid() != 0 && runtime.GOOS != "windows" {
		ro := filepath.Join(dir, "readonly")
		if err := os.Mkdir(ro, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := s.SetString("integrations.resolve.scriptsDir", ro); err == nil {
			t.Errorf("SetString(%q) accepted an unwritable folder", ro)
		}
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Errorf("config.yaml changed by rejected values:\n%s", after)
	}

	if err := s.SetString("integrations.resolve.scriptsDir", dir); err != nil {
		t.Fatalf("existing directory rejected: %v", err)
	}
	onDisk, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := onDisk.Integrations.Resolve.ScriptsDir; got != dir {
		t.Errorf("scriptsDir on disk = %q, want %q", got, dir)
	}
	if got := s.Snapshot().ResolveScriptsDir; got != dir {
		t.Errorf("SettingsView.ResolveScriptsDir = %q, want %q", got, dir)
	}
	if err := s.SetString("integrations.resolve.scriptsDir", ""); err != nil {
		t.Errorf("empty (auto-detect) rejected: %v", err)
	}
	onDisk, err = config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := onDisk.Integrations.Resolve.ScriptsDir; got != "" {
		t.Errorf("scriptsDir on disk after empty save = %q, want empty", got)
	}
	if got := s.Snapshot().ResolveScriptsDir; got != "" {
		t.Errorf("SettingsView.ResolveScriptsDir after empty save = %q, want empty", got)
	}
	// A trailing slash is persisted in cleaned form.
	if err := s.SetString("integrations.resolve.scriptsDir", dir+"/"); err != nil {
		t.Fatal(err)
	}
	onDisk, _ = config.Load(path)
	if got := onDisk.Integrations.Resolve.ScriptsDir; got != dir {
		t.Errorf("scriptsDir on disk = %q, want cleaned %q", got, dir)
	}
}
