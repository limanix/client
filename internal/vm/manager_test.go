package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/limanix/client/internal/config"
	"github.com/limanix/client/internal/domain"
	"github.com/limanix/client/internal/filesystem"
	"github.com/limanix/client/internal/guest"
	"github.com/limanix/client/internal/lima"
	"github.com/limanix/client/internal/managedhome"
	"github.com/limanix/client/internal/modules"
	"github.com/limanix/client/internal/nixos"
	"github.com/limanix/client/internal/state"
	"github.com/limanix/client/internal/terminal"
	"github.com/sirupsen/logrus"
	"golang.org/x/crypto/ssh"
)

type backendCall struct {
	Operation string
	Name      string
	Force     bool
	Arguments []string
}

const testUserKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOwnTestKeyOfLimaForTheDevelopmentAccount lima"

type fakeBackend struct {
	callsMu           sync.Mutex
	instances         map[string]lima.Instance
	calls             []backendCall
	failOn            string
	shellExit         int
	shellColors       terminal.Colors
	onValidate        func()
	onBuild           func()
	rejectStoppedStop bool
	disk              *domain.DiskUsage
	unfinalized       bool

	// checks answers lmx doctor and lmx net check.
	checks string
}

func (f *fakeBackend) called(operation, name string, force bool, args []string) error {
	f.callsMu.Lock()
	defer f.callsMu.Unlock()

	f.calls = append(f.calls, backendCall{operation, name, force, append([]string(nil), args...)})
	if f.failOn == operation {
		return fmt.Errorf("backend diagnostic with sensitive-test-token: %s", operation)
	}
	return nil
}

func (f *fakeBackend) Preflight(_ context.Context, cfg config.Config) error {
	return f.called("preflight", string(cfg.Name), false, nil)
}

func (f *fakeBackend) FetchAll(context.Context) ([]lima.Instance, error) {
	if err := f.called("fetch_all", "", false, nil); err != nil {
		return nil, err
	}
	instances := make([]lima.Instance, 0, len(f.instances))
	for _, instance := range f.instances {
		instances = append(instances, instance)
	}
	return instances, nil
}

func (f *fakeBackend) Fetch(_ context.Context, name string) (lima.Instance, error) {
	if err := f.called("fetch", name, false, nil); err != nil {
		return lima.Instance{}, err
	}
	instance, ok := f.instances[name]
	if !ok {
		return lima.Instance{}, fs.ErrNotExist
	}
	return instance, nil
}

func (f *fakeBackend) Validate(_ context.Context, template string) error {
	if err := f.called("validate", "", false, nil); err != nil {
		return err
	}
	if _, err := templateSize(template, "disk"); err != nil {
		return err
	}
	if f.onValidate != nil {
		f.onValidate()
	}
	return nil
}

func templatePort(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var template struct {
		SSH struct {
			LocalPort int `json:"localPort"`
		} `json:"ssh"`
	}
	if json.Unmarshal(data, &template) != nil {
		return 0
	}
	return template.SSH.LocalPort
}

func templateSize(path, field string) (*int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var template map[string]json.RawMessage
	if err := json.Unmarshal(data, &template); err != nil {
		return nil, err
	}
	var value string
	if err := json.Unmarshal(template[field], &value); err != nil {
		return nil, err
	}
	disk, err := domain.ParseByteSize(value)
	if err != nil {
		return nil, err
	}
	size := int64(disk)
	return &size, nil
}

func (f *fakeBackend) Create(_ context.Context, name, template string) error {
	if err := f.called("create", name, false, nil); err != nil {
		return err
	}
	disk, err := templateSize(template, "disk")
	if err != nil {
		return err
	}
	memory, err := templateSize(template, "memory")
	if err != nil {
		return err
	}
	f.instances[name] = lima.Instance{
		Name: name, Status: lima.Stopped, Disk: disk, Memory: memory,
		Networks: []lima.Network{{MACAddress: "52:55:55:4a:e4:84", Shared: true}},
		SSHPort:  templatePort(template),
	}
	return nil
}

func (f *fakeBackend) Start(_ context.Context, name string) error {
	if err := f.called("start", name, false, nil); err != nil {
		return err
	}
	instance := f.instances[name]
	instance.Status = lima.Running
	f.instances[name] = instance
	return nil
}

func (f *fakeBackend) Stop(_ context.Context, name string) error {
	if err := f.called("stop", name, false, nil); err != nil {
		return err
	}
	instance := f.instances[name]
	if f.rejectStoppedStop && instance.Status == lima.Stopped {
		return errors.New("VM was stopped externally; redundant stop rejected")
	}
	instance.Status = lima.Stopped
	f.instances[name] = instance
	return nil
}

func (f *fakeBackend) Delete(_ context.Context, name string, force bool) error {
	if err := f.called("delete", name, force, nil); err != nil {
		return err
	}
	delete(f.instances, name)
	return nil
}

func (f *fakeBackend) Edit(_ context.Context, name, template string) error {
	if err := f.called("edit", name, false, nil); err != nil {
		return err
	}
	disk, err := templateSize(template, "disk")
	if err != nil {
		return err
	}
	memory, err := templateSize(template, "memory")
	if err != nil {
		return err
	}
	instance := f.instances[name]
	instance.Disk = disk
	instance.Memory = memory
	instance.SSHPort = templatePort(template)
	f.instances[name] = instance
	return nil
}

func (f *fakeBackend) PruneImages(context.Context) error {
	return nil
}

func (f *fakeBackend) UserKey(context.Context) (lima.UserKey, error) {
	return lima.UserKey{Public: testUserKey, PrivateFile: "/lima/_config/user"}, nil
}

func (f *fakeBackend) Dial(context.Context, string) (*ssh.Client, error) {
	return nil, errors.New("SSH is not available in tests")
}

func (f *fakeBackend) Run(_ context.Context, name string, args []string, _ bool) (string, error) {
	if err := f.called("run", name, false, args); err != nil {
		return "", err
	}
	return f.answer(strings.Join(args, " "))
}

// answer replies to guest lmx commands like a guest with the disk usage f.disk.
func (f *fakeBackend) answer(command string) (string, error) {
	failed := errors.New("exit status 1")
	disk, err := json.Marshal(f.disk)
	if err != nil {
		return "", err
	}
	switch {
	case strings.HasPrefix(command, "sudo lmx store reserve"):
		if f.disk != nil && f.disk.Below(domain.DiskMinimumPercent) {
			return `{"contract":1,"ok":false,"error":{"code":"disk.low","message":"Disk low.","details":{"after":` + string(disk) + `}}}`, failed
		}
		return `{"contract":1,"ok":true,"data":{"freed_bytes":0,"collected":false}}`, nil
	case strings.HasPrefix(command, "sudo lmx status --wait") && f.unfinalized:
		return `{"contract":1,"ok":false,"error":{"code":"finalize.failed","message":"Finalizing generation failed."}}`, failed
	case strings.HasPrefix(command, "sudo lmx doctor"), strings.HasPrefix(command, "sudo lmx net check"):
		return f.checks, nil
	case strings.HasPrefix(command, "sudo lmx status"):
		return `{"contract":1,"ok":true,"data":{"disk":` + string(disk) + `,"interfaces":[{"name":"enp0s1","mac":"52:55:55:4a:e4:84","ipv4":["192.0.2.10"]}]}}`, nil
	}
	return "", nil
}

func (f *fakeBackend) Stream(_ context.Context, name string, args []string, output io.Writer) error {
	if f.onBuild != nil {
		f.onBuild()
	}
	if err := f.called("stream", name, false, args); err != nil {
		return err
	}
	_, err := io.WriteString(output, `{"contract":1,"ok":true,"data":{"generation":"`+args[4]+`","state":"restart_required"}}`+"\n")
	return err
}

func (f *fakeBackend) Shell(_ context.Context, name string, args []string, colors terminal.Colors) (int, error) {
	if err := f.called("shell", name, false, args); err != nil {
		return 1, err
	}
	f.shellColors = colors
	return f.shellExit, nil
}

func (f *fakeBackend) ShellWithAgent(_ context.Context, name, user string, args []string, colors terminal.Colors) (int, error) {
	if err := f.called("shell_with_agent", name, false, append([]string{user}, args...)); err != nil {
		return 1, err
	}
	f.shellColors = colors
	return f.shellExit, nil
}

type fixtureData struct {
	root    string
	project string
	store   *state.Store
	backend *fakeBackend
	manager *Manager
}

func fixture(t *testing.T) fixtureData {
	t.Helper()
	root, err := filesystem.Resolve(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "external-project")
	if err = os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(project, "keep.txt"), []byte("external data"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := state.NewStore(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	backend := &fakeBackend{instances: make(map[string]lima.Instance)}
	manager := testManager(t, store, backend)
	return fixtureData{root, project, store, backend, manager}
}

func (f fixtureData) configuration(name string) config.Config {
	cfg := config.Default()
	cfg.Name = domain.VMName(name)
	cfg.Resources.Arch = domain.ARM64
	cfg.Home.Root = filepath.Join(f.root, "homes")
	cfg.Env = map[domain.EnvName]domain.EnvValue{"TOKEN": "sensitive-test-token"}
	cfg.Mounts = []config.Mount{{Mode: "rw", Source: f.project, Target: "/workspace"}}
	return cfg
}

func (f fixtureData) writeConfig(t *testing.T, cfg config.Config) string {
	t.Helper()
	path := filepath.Join(f.root, string(cfg.Name)+".toml")
	data, err := config.Render(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCreateAndUpdateCreateMissingMountSources(t *testing.T) {
	f := fixture(t)
	t.Setenv("HOME", f.root)

	var notices []string
	f.manager.Notice = func(format string, args ...any) { notices = append(notices, fmt.Sprintf(format, args...)) }

	cfg := f.configuration("sandbox")
	cfg.Mounts = append(cfg.Mounts, config.Mount{Source: "~/agents/claude", Target: "/mnt/claude", Mode: "rw"})

	checkDirectory := func(path string) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("expected private mount source directory at %q, got %v: %v", path, info, err)
		}
	}

	if _, err := f.manager.Create(context.Background(), f.writeConfig(t, cfg)); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(f.root, "agents", "claude")
	checkDirectory(claude)
	if want := "created " + claude + " for mounts[1].source"; len(notices) != 1 || notices[0] != want {
		t.Fatalf("expected one notice %q, got %q", want, notices)
	}

	notices = nil
	cfg.Mounts = append(cfg.Mounts, config.Mount{Source: "./data/fixtures", Target: "/mnt/fixtures", Mode: "rw"})
	if _, err := f.manager.Update(context.Background(), f.writeConfig(t, cfg)); err != nil {
		t.Fatal(err)
	}
	fixtures := filepath.Join(f.root, "data", "fixtures")
	checkDirectory(fixtures)
	if want := "created " + fixtures + " for mounts[2].source"; len(notices) != 1 || notices[0] != want {
		t.Fatalf("existing sources must not be reported, expected one notice %q, got %q", want, notices)
	}
}

func TestReadOnlyMountSourceMustExist(t *testing.T) {
	f := fixture(t)
	t.Setenv("HOME", f.root)

	var notices []string
	f.manager.Notice = func(format string, args ...any) { notices = append(notices, fmt.Sprintf(format, args...)) }

	cfg := f.configuration("sandbox")
	cfg.Mounts = append(cfg.Mounts, config.Mount{Source: "~/keys", Target: "/mnt/keys", Mode: "ro"})

	_, err := f.manager.Create(context.Background(), f.writeConfig(t, cfg))
	if err == nil || !strings.Contains(err.Error(), "mounts[1].source") {
		t.Fatalf("expected mount source error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(f.root, "keys")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("read-only source was created: %v", statErr)
	}
	if len(notices) != 0 {
		t.Fatalf("unexpected notices: %q", notices)
	}
	if _, loadErr := f.store.Load(cfg.Name); loadErr == nil {
		t.Fatal("a rejected configuration left a VM record")
	}

	if err = os.Mkdir(filepath.Join(f.root, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err = f.manager.Create(context.Background(), f.writeConfig(t, cfg)); err != nil {
		t.Fatal(err)
	}
}

func TestCreateRejectsFileMountSource(t *testing.T) {
	f := fixture(t)
	cfg := f.configuration("sandbox")
	cfg.Mounts[0].Source = filepath.Join(f.project, "keep.txt")

	if _, err := f.manager.Create(context.Background(), f.writeConfig(t, cfg)); err == nil || !strings.Contains(err.Error(), "mounts[0].source") {
		t.Fatalf("expected mount source error, got %v", err)
	}
}

func TestSocketPreflightLeavesHomeAndStateUnallocated(t *testing.T) {
	for _, test := range []struct {
		length int
		error  string
	}{
		{50, "SSH socket path"},
		{63, "maximum length"},
	} {
		t.Run(fmt.Sprintf("name-length=%d", test.length), func(t *testing.T) {
			f := fixture(t)
			limaRoot := filepath.Join(f.root, "lima")
			t.Setenv("LIMA_HOME", limaRoot)
			manager := testManager(t, f.store, lima.NewClient(nil))
			cfg := f.configuration(strings.Repeat("n", test.length))
			_, err := manager.Create(context.Background(), f.writeConfig(t, cfg))
			if err == nil || !strings.Contains(err.Error(), test.error) {
				t.Fatalf("expected Lima name preflight rejection, got %v", err)
			}
			assertAbsent(t, cfg.Home.Root)
			assertAbsent(t, f.store.Root())
			assertAbsent(t, limaRoot)
		})
	}
}

func (f fixtureData) create(t *testing.T, name string) (domain.Instance, string) {
	t.Helper()
	path := f.writeConfig(t, f.configuration(name))
	instance, err := f.manager.Create(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return instance, path
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected %q absent: %v", path, err)
	}
}

func assertExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %q exists: %v", path, err)
	}
}

func (f fixtureData) instanceDirectory(t *testing.T, name domain.VMName) string {
	t.Helper()
	directory, err := f.store.InstanceDir(name)
	if err != nil {
		t.Fatal(err)
	}
	return directory
}

func TestCreateReadyKeepsSecretsOutOfStateWithNoOptionalModules(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	if instance.Status != domain.Ready {
		t.Fatalf("state %s", instance.Status)
	}
	loaded, err := f.store.Load(instance.Identity.Name)
	if err != nil || loaded != instance {
		t.Fatalf("saved %+v: %v", loaded, err)
	}
	entries, err := os.ReadDir(instance.Identity.Home)
	if err != nil || len(entries) != 0 {
		t.Fatalf("new home not empty: %v %v", entries, err)
	}
	directory := f.instanceDirectory(t, instance.Identity.Name)
	for _, name := range []string{"identity.json", "instance.json"} {
		data, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "sensitive-test-token") || strings.Contains(string(data), "config_path") {
			t.Fatalf("secret/config leaked into %s: %s", name, data)
		}
	}
	generation, err := f.store.GenerationDir(instance)
	if err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, filepath.Join(generation, "sources"))
	runtimeData, err := os.ReadFile(filepath.Join(generation, "flake", "runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	var runtime struct {
		Modules []string `json:"modules"`
	}
	if err = json.Unmarshal(runtimeData, &runtime); err != nil {
		t.Fatal(err)
	}
	// Without [nixos] modules, the shell preset's components follow the public declarations.
	for _, module := range runtime.Modules {
		shared := strings.HasPrefix(module, "modules/lmx/_shared/") && !strings.HasPrefix(module, "modules/lmx/_shared/internal/")
		if !shared && !strings.HasPrefix(module, "modules/lmx/shell/") {
			t.Fatalf("empty selection enabled a non-public module: %s", module)
		}
	}
	infos, err := f.manager.FetchAll(context.Background())
	if err != nil || len(infos) != 1 || infos[0].Address != "192.0.2.10" {
		t.Fatalf("typed listing %+v: %v", infos, err)
	}
}

func TestCreateBeforeBackendFailureRemovesPreparedStateAndHome(t *testing.T) {
	for _, stage := range []string{"validate", "home"} {
		t.Run(stage, func(t *testing.T) {
			f := fixture(t)
			path := f.writeConfig(t, f.configuration("sandbox"))
			if stage == "validate" {
				f.backend.failOn = "validate"
			} else {
				f.manager.homes.(*testHomes).create = func(domain.Identity) (string, error) { return "", errors.New("home allocation denied") }
			}
			instance, err := f.manager.Create(context.Background(), path)
			if err == nil {
				t.Fatal("creation succeeded despite preparation failure")
			}
			assertAbsent(t, f.instanceDirectory(t, instance.Identity.Name))
			assertAbsent(t, instance.Identity.Home)
			if len(f.backend.instances) != 0 {
				t.Fatal("backend was created before preparation completed")
			}
		})
	}
}

func TestCreateGuestFailureKeepsRecoverableOwnershipAndUpdateRecovers(t *testing.T) {
	f := fixture(t)
	path := f.writeConfig(t, f.configuration("sandbox"))
	f.backend.failOn = "run"
	if _, err := f.manager.Create(context.Background(), path); err == nil {
		t.Fatal("create succeeded despite rebuild failure")
	}
	instance, err := f.store.Load("sandbox")
	if err != nil || instance.Status != domain.Failed || instance.Error == nil {
		t.Fatalf("failed create not recoverable: %+v %v", instance, err)
	}
	if strings.Contains(*instance.Error, "sensitive-test-token") {
		t.Fatal("backend diagnostic leaked into persistent state")
	}
	assertExists(t, instance.Identity.Home)
	f.backend.failOn = ""
	updated, err := f.manager.Update(context.Background(), path)
	if err != nil || updated.Status != domain.Ready || updated.Identity != instance.Identity {
		t.Fatalf("recovery update %+v: %v", updated, err)
	}
}

type firstSaveFailureStore struct {
	*state.Store
	failed  bool
	failure error
}

func (s *firstSaveFailureStore) Save(instance domain.Instance) error {
	if !s.failed {
		s.failed = true
		return s.failure
	}
	return s.Store.Save(instance)
}

func TestFailedHomeCleanupRetainsIdentityForRecovery(t *testing.T) {
	f := fixture(t)
	saveFailure := errors.New("first state save unavailable")
	removeFailure := errors.New("home cleanup denied")
	f.manager.store = &firstSaveFailureStore{Store: f.store, failure: saveFailure}
	f.manager.homes.(*testHomes).remove = func(domain.Identity) error { return removeFailure }
	path := f.writeConfig(t, f.configuration("sandbox"))
	result, err := f.manager.Create(context.Background(), path)
	if !errors.Is(err, saveFailure) || !errors.Is(err, removeFailure) {
		t.Fatalf("original errors not retained: %v", err)
	}
	loaded, err := f.store.Load(result.Identity.Name)
	if err != nil || loaded.Identity != result.Identity || loaded.Status != domain.Failed {
		t.Fatalf("cleanup orphaned home ownership: %+v %v", loaded, err)
	}
	assertExists(t, result.Identity.Home)
	if len(f.backend.instances) != 0 {
		t.Fatal("backend creation started after local preparation failure")
	}
	f.manager.homes.(*testHomes).remove = (&managedhome.Manager{}).Remove
	if _, err := f.manager.Delete(context.Background(), result.Identity.Name, false, true); err != nil {
		t.Fatal("retained identity cannot recover deletion:", err)
	}
	assertAbsent(t, result.Identity.Home)
}

func TestCanceledCreateCleansHomeBeforeBackendCreation(t *testing.T) {
	f := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.manager.homes.(*testHomes).create = func(identity domain.Identity) (string, error) {
		home, err := (&managedhome.Manager{}).Create(identity)
		cancel()
		return home, err
	}
	result, err := f.manager.Create(ctx, f.writeConfig(t, f.configuration("sandbox")))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel ignored: %v", err)
	}
	assertAbsent(t, result.Identity.Home)
	assertAbsent(t, f.instanceDirectory(t, result.Identity.Name))
	if len(f.backend.instances) != 0 {
		t.Fatal("backend was created after cancellation")
	}
}

func TestFailedUpdateRetriesPruneAllStaleGenerations(t *testing.T) {
	f := fixture(t)
	first, path := f.create(t, "sandbox")
	f.backend.failOn = "run"
	for range 2 {
		if _, err := f.manager.Update(context.Background(), path); err == nil {
			t.Fatal("update succeeded despite guest failure")
		}
	}
	generation, err := f.store.GenerationDir(first)
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(generation)
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 4 {
		t.Fatalf("failed generations lost: %v %v", entries, err)
	}
	f.backend.failOn = ""
	updated, err := f.manager.Update(context.Background(), path)
	if err != nil || updated.Status != domain.Ready || updated.Identity != first.Identity {
		t.Fatalf("retry %+v: %v", updated, err)
	}
	entries, err = os.ReadDir(parent)
	if err != nil || len(entries) != 2 || !slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == updated.Generation }) {
		t.Fatalf("stale generations remain: %v %v", entries, err)
	}
}

func TestSuccessfulUpdateCleanupFailureOnlyWarns(t *testing.T) {
	for _, failure := range []string{"remove", "listing"} {
		t.Run(failure, func(t *testing.T) {
			f := fixture(t)
			first, path := f.create(t, "sandbox")
			generation, err := f.store.GenerationDir(first)
			if err != nil {
				t.Fatal(err)
			}
			parent := filepath.Dir(generation)
			var warnings []string
			f.manager.Warn = func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
			if failure == "remove" {
				f.manager.generations.removeAll = func(path string) error {
					if filepath.Dir(path) == parent {
						return errors.New("cleanup denied")
					}
					return os.RemoveAll(path)
				}
			} else {
				f.manager.generations.readDir = func(path string) ([]os.DirEntry, error) {
					if path == parent {
						return nil, errors.New("listing denied")
					}
					return os.ReadDir(path)
				}
			}
			updated, err := f.manager.Update(context.Background(), path)
			if err != nil || updated.Status != domain.Ready || updated.Error != nil || len(warnings) != 1 {
				t.Fatalf("cleanup changed operation outcome: %+v %v %v", updated, err, warnings)
			}
			loaded, err := f.store.Load(first.Identity.Name)
			if err != nil || loaded != updated {
				t.Fatalf("ready commit lost: %+v %v", loaded, err)
			}
			if !strings.Contains(warnings[0], "could not be") {
				t.Fatalf("unexpected warning %q", warnings[0])
			}
		})
	}
}

// assertGuestApplied checks that the guest applied the recorded generation and waited for it after the restart.
func (f fixtureData) assertGuestApplied(t *testing.T, instance domain.Instance) {
	t.Helper()
	apply := f.firstCall(func(call backendCall) bool {
		return call.Operation == "stream" && slices.Contains(call.Arguments, instance.Generation)
	})
	start := slices.IndexFunc(f.backend.calls[max(apply, 0):], func(call backendCall) bool { return call.Operation == "start" })
	wait := f.firstCall(func(call backendCall) bool {
		return slices.Contains(call.Arguments, "--wait") && slices.Contains(call.Arguments, instance.Generation)
	})
	if apply < 0 || start < 0 || wait < apply+start {
		t.Fatalf("the guest must apply generation %s, restart and wait for it: %v", instance.Generation, f.backend.calls)
	}
}

func TestReadyVMRunsTheRecordedGeneration(t *testing.T) {
	f := fixture(t)
	created, path := f.create(t, "sandbox")
	f.assertGuestApplied(t, created)
	f.backend.calls = nil
	updated, err := f.manager.Update(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	f.assertGuestApplied(t, updated)
	if got := updateEffects(f.backend.calls); !slices.Equal(got, []string{"stream", "stop", "edit", "start"}) {
		t.Fatalf("update without resource growth must build before restarting: %v", got)
	}
}

func TestUnfinalizedGenerationIsReadyWithWarning(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		t.Run(operation, func(t *testing.T) {
			f := fixture(t)
			path := f.writeConfig(t, f.configuration("sandbox"))
			if operation == "update" {
				if _, err := f.manager.Create(context.Background(), path); err != nil {
					t.Fatal(err)
				}
			}
			var warnings []string
			f.manager.Warn = func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) }
			f.backend.unfinalized = true
			apply := f.manager.Create
			if operation == "update" {
				apply = f.manager.Update
			}
			instance, err := apply(context.Background(), path)
			if err != nil || instance.Status != domain.Ready || len(warnings) != 1 ||
				warnings[0] != "VM 'sandbox' is ready, but lmx reported: Finalizing generation failed." {
				t.Fatalf("an unfinalized generation changed the outcome: %+v %v %q", instance, err, warnings)
			}
			loaded, err := f.store.Load(instance.Identity.Name)
			if err != nil || loaded != instance {
				t.Fatalf("ready commit lost: %+v %v", loaded, err)
			}
		})
	}
}

// firstCall returns the index of the first backend call matching the predicate, or -1.
func (f fixtureData) firstCall(match func(backendCall) bool) int {
	return slices.IndexFunc(f.backend.calls, match)
}

func TestListReportsRunningGuestDisk(t *testing.T) {
	f := fixture(t)
	f.create(t, "sandbox")
	f.backend.disk = &domain.DiskUsage{Bytes: 4000000, FreeBytes: 2000000, Inodes: 1000000, FreeInodes: 500000}
	infos, err := f.manager.FetchAll(context.Background())
	if err != nil || len(infos) != 1 || infos[0].Disk == nil || infos[0].Disk.FreeInodes != 500000 {
		t.Fatalf("guest disk usage not listed: %+v %v", infos, err)
	}
}

func TestForceAndRemoveHomeAreIndependent(t *testing.T) {
	for _, force := range []bool{false, true} {
		for _, removeHome := range []bool{false, true} {
			t.Run(fmt.Sprintf("force=%t/remove-home=%t", force, removeHome), func(t *testing.T) {
				f := fixture(t)
				instance, _ := f.create(t, "sandbox")
				if err := os.WriteFile(filepath.Join(instance.Identity.Home, "guest-file"), []byte("guest data"), 0o600); err != nil {
					t.Fatal(err)
				}
				f.backend.calls = nil
				home, err := f.manager.Delete(context.Background(), instance.Identity.Name, force, removeHome)
				if err != nil || home != instance.Identity.Home {
					t.Fatalf("delete %q: %v", home, err)
				}
				var sawStop, sawDelete bool
				for _, call := range f.backend.calls {
					if call.Operation == "stop" {
						sawStop = true
					}
					if call.Operation == "delete" {
						sawDelete = true
						if call.Force != force {
							t.Fatal("force option was not passed to Lima")
						}
					}
				}
				if !sawDelete || sawStop == force {
					t.Fatalf("incorrect backend deletion calls: %+v", f.backend.calls)
				}
				archive := filepath.Join(f.store.Root(), "homes", filepath.Base(instance.Identity.Home)+".json")
				if removeHome {
					assertAbsent(t, instance.Identity.Home)
					assertAbsent(t, archive)
				} else {
					assertExists(t, filepath.Join(instance.Identity.Home, "guest-file"))
					assertExists(t, archive)
				}
				assertAbsent(t, f.instanceDirectory(t, instance.Identity.Name))
				data, err := os.ReadFile(filepath.Join(f.project, "keep.txt"))
				if err != nil || string(data) != "external data" {
					t.Fatalf("removed external mount: %q %v", data, err)
				}
			})
		}
	}
}

func TestPreservedHomesStayKnownAfterNameReuse(t *testing.T) {
	f := fixture(t)
	var homes []string
	for range 2 {
		instance, _ := f.create(t, "sandbox")
		if _, err := f.manager.Delete(context.Background(), instance.Identity.Name, false, false); err != nil {
			t.Fatal(err)
		}
		homes = append(homes, instance.Identity.Home)
	}
	entries, err := os.ReadDir(filepath.Join(f.store.Root(), "homes"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("retained ownership records lost: %v %v", entries, err)
	}
	var recordedHomes []string
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(f.store.Root(), "homes", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var identity struct {
			Home string `json:"home"`
		}
		if err = json.Unmarshal(data, &identity); err != nil {
			t.Fatal(err)
		}
		recordedHomes = append(recordedHomes, identity.Home)
		assertExists(t, identity.Home)
	}
	sort.Strings(homes)
	sort.Strings(recordedHomes)
	if !reflect.DeepEqual(homes, recordedHomes) {
		t.Fatalf("recorded homes %v, want %v", recordedHomes, homes)
	}
}

type archiveFailureStore struct {
	*state.Store
	failure error
}

func (s *archiveFailureStore) PreserveHome(identity domain.Identity) (string, error) {
	if s.failure != nil {
		return "", s.failure
	}
	return s.Store.PreserveHome(identity)
}

func TestFailedHomeArchiveKeepsIdentityForDeleteRetry(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	failure := errors.New("archive unavailable")
	store := &archiveFailureStore{f.store, failure}
	f.manager.store = store
	if _, err := f.manager.Delete(context.Background(), instance.Identity.Name, false, false); !errors.Is(err, failure) {
		t.Fatalf("delete ignored archival failure: %v", err)
	}
	if _, exists := f.backend.instances[instance.Identity.LimaName()]; exists {
		t.Fatal("backend was not deleted")
	}
	identity, err := f.store.LoadIdentity(instance.Identity.Name)
	if err != nil || identity != instance.Identity {
		t.Fatalf("lost retry identity: %+v %v", identity, err)
	}
	assertExists(t, instance.Identity.Home)
	store.failure = nil
	if _, err = f.manager.Delete(context.Background(), instance.Identity.Name, false, false); err != nil {
		t.Fatal("archive retry failed:", err)
	}
	assertAbsent(t, f.instanceDirectory(t, instance.Identity.Name))
	assertExists(t, filepath.Join(f.store.Root(), "homes", filepath.Base(instance.Identity.Home)+".json"))
}

func TestRemoveHomeClearsAnAlreadyArchivedIdentity(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	archive, err := f.store.PreserveHome(instance.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Delete(context.Background(), instance.Identity.Name, false, true); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, instance.Identity.Home)
	assertAbsent(t, archive)
}

func TestForceDeleteRecoversFromFailedOrderlyStopAndKeepsHome(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	f.backend.failOn = "stop"
	if _, err := f.manager.Delete(context.Background(), instance.Identity.Name, false, false); err == nil {
		t.Fatal("orderly delete unexpectedly succeeded")
	}
	if _, err := f.manager.Delete(context.Background(), instance.Identity.Name, true, false); err != nil {
		t.Fatal("force delete could not recover:", err)
	}
	assertExists(t, instance.Identity.Home)
	if _, exists := f.backend.instances[instance.Identity.LimaName()]; exists {
		t.Fatal("force delete left backend instance")
	}
}

func TestCorruptRuntimeIsListedAndCanBeDeleted(t *testing.T) {
	f := fixture(t)
	broken, _ := f.create(t, "broken")
	healthy, _ := f.create(t, "healthy")
	if err := os.WriteFile(filepath.Join(f.instanceDirectory(t, broken.Identity.Name), "instance.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	infos, err := f.manager.FetchAll(context.Background())
	if err != nil || len(infos) != 2 || infos[0].Name != "broken" || infos[0].Error == nil || infos[0].OperationStatus != nil || infos[1].OperationStatus == nil || *infos[1].OperationStatus != domain.Ready {
		t.Fatalf("corruption broke typed list: %+v %v", infos, err)
	}
	if _, err = f.manager.Delete(context.Background(), broken.Identity.Name, true, true); err != nil {
		t.Fatal("corrupt runtime blocked ownership deletion:", err)
	}
	assertAbsent(t, broken.Identity.Home)
	if _, exists := f.backend.instances[healthy.Identity.LimaName()]; !exists {
		t.Fatal("deleting corrupt VM affected a healthy VM")
	}
}

func TestUpdateRefreshesBackendStatusAfterPreparation(t *testing.T) {
	f := fixture(t)
	instance, path := f.create(t, "sandbox")
	f.backend.onValidate = func() {
		actual := f.backend.instances[instance.Identity.LimaName()]
		actual.Status = lima.Stopped
		f.backend.instances[actual.Name] = actual
	}
	f.backend.rejectStoppedStop = true
	updated, err := f.manager.Update(context.Background(), path)
	if err != nil || updated.Status != domain.Ready || f.backend.instances[instance.Identity.LimaName()].Status != lima.Running {
		t.Fatalf("update used stale status: %+v %v", updated, err)
	}
}

func TestUpdateRechecksDiskBeforeStoppingVM(t *testing.T) {
	grownDisk := int64(20 * domain.GiB)
	for _, test := range []struct {
		name    string
		disk    *int64
		status  lima.Status
		message string
	}{
		{name: "grown", disk: &grownDisk, status: lima.Running, message: "shrinking"},
		{name: "unavailable", status: lima.Unknown, message: "did not report the disk size"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := fixture(t)
			instance, path := f.create(t, "sandbox")
			f.backend.calls = nil
			f.backend.onValidate = func() {
				actual := f.backend.instances[instance.Identity.LimaName()]
				actual.Disk = test.disk
				actual.Status = test.status
				f.backend.instances[actual.Name] = actual
			}
			_, err := f.manager.Update(context.Background(), path)
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("update ignored changed disk metadata: %v", err)
			}
			for _, call := range f.backend.calls {
				if call.Operation == "stop" || call.Operation == "edit" || call.Operation == "start" {
					t.Fatalf("invalid disk update changed the backend: %+v", call)
				}
			}
			if f.backend.instances[instance.Identity.LimaName()].Status != test.status {
				t.Fatal("invalid disk update changed the reported VM status")
			}
			f.backend.onValidate = nil
			actual := f.backend.instances[instance.Identity.LimaName()]
			size := int64(20 * domain.GiB)
			actual.Disk = &size
			f.backend.instances[actual.Name] = actual
			cfg := f.configuration("sandbox")
			cfg.Resources.Disk = domain.ByteSize(size)
			updated, err := f.manager.Update(context.Background(), f.writeConfig(t, cfg))
			if err != nil || updated.Identity != instance.Identity || updated.Status != domain.Ready {
				t.Fatalf("valid retry could not recover: %+v %v", updated, err)
			}
		})
	}
}

func TestUpdateAddsBundledAndImportedModulesToExistingVM(t *testing.T) {
	f := fixture(t)
	first, _ := f.create(t, "sandbox")
	keep := filepath.Join(first.Identity.Home, "manual-install-state")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(f.root, "custom-module")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "default.nix"), []byte("{ ... }: { services.openssh.enable = true; }"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.generations.modules.Add(context.Background(), "custom", source); err != nil {
		t.Fatal(err)
	}
	cfg := f.configuration("sandbox")
	cfg.Shell = config.Shell{Preset: config.PresetMinimal, Prompt: config.None, Editor: config.None, Multiplexer: config.None}
	cfg.Toolchains.Rust = "stable"
	cfg.NixOS.Modules = []domain.ModuleID{"lmx:docker", "third-party:custom"}
	updated, err := f.manager.Update(context.Background(), f.writeConfig(t, cfg))
	if err != nil || updated.Identity != first.Identity || updated.Status != domain.Ready {
		t.Fatalf("module update %+v: %v", updated, err)
	}
	generation, err := f.store.GenerationDir(updated)
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{"lmx/shell/cli-tools", "lmx/toolchains/rust", "lmx/modules/docker", "0003"} {
		assertExists(t, filepath.Join(generation, "flake", "modules", directory, "default.nix"))
	}
	data, err := os.ReadFile(keep)
	if err != nil || string(data) != "keep" {
		t.Fatalf("module update discarded home state: %q %v", data, err)
	}
}

func TestUpdateChecksActualDiskAfterFailedGrowth(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	cfg := f.configuration("sandbox")
	cfg.Resources.Disk = domain.ByteSize(20 * domain.GiB)
	f.backend.failOn = "edit"
	if _, err := f.manager.Update(context.Background(), f.writeConfig(t, cfg)); err == nil {
		t.Fatal("failed disk edit unexpectedly succeeded")
	}
	if *f.backend.instances[instance.Identity.LimaName()].Disk != 10*domain.GiB {
		t.Fatal("failed edit changed actual disk")
	}
	f.backend.failOn = ""
	cfg.Resources.Disk = domain.ByteSize(10 * domain.GiB)
	if _, err := f.manager.Update(context.Background(), f.writeConfig(t, cfg)); err != nil {
		t.Fatal("failed growth blocked retry at actual size:", err)
	}
	actual := f.backend.instances[instance.Identity.LimaName()]
	size := int64(20 * domain.GiB)
	actual.Disk = &size
	f.backend.instances[actual.Name] = actual
	if _, err := f.manager.Update(context.Background(), f.writeConfig(t, cfg)); err == nil || !strings.Contains(err.Error(), "shrinking") {
		t.Fatalf("shrinking actual disk was accepted: %v", err)
	}
}

func TestUpdateCannotChangeImmutableIdentity(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	for _, change := range []func(*config.Config){
		func(c *config.Config) { c.User.Name = "another" },
		func(c *config.Config) { c.User.Home = "/home/another" },
		func(c *config.Config) { c.Home.Root = filepath.Join(f.root, "other") },
		func(c *config.Config) { c.Resources.Arch = domain.AMD64 },
	} {
		cfg := f.configuration("sandbox")
		change(&cfg)
		if _, err := f.manager.Update(context.Background(), f.writeConfig(t, cfg)); err == nil || !strings.Contains(err.Error(), "cannot change") {
			t.Fatalf("immutable update accepted: %v", err)
		}
		loaded, err := f.store.Load(instance.Identity.Name)
		if err != nil || loaded != instance {
			t.Fatalf("immutable check mutated state: %+v %v", loaded, err)
		}
	}
}

func TestLifecycleDoesNotNeedOriginalConfigurationOrMutableRecord(t *testing.T) {
	f := fixture(t)
	instance, path := f.create(t, "sandbox")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.instanceDirectory(t, instance.Identity.Name), "instance.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.Stop(context.Background(), instance.Identity.Name); err != nil {
		t.Fatal("stop depended on mutable/config format:", err)
	}
	if err := f.manager.Start(context.Background(), instance.Identity.Name); err != nil {
		t.Fatal("start depended on mutable/config format:", err)
	}
	if _, err := f.manager.Delete(context.Background(), instance.Identity.Name, false, true); err != nil {
		t.Fatal("delete depended on mutable/config format:", err)
	}
}

func TestOtherVMAndRegistryOperateWhileFirstVMIsLocked(t *testing.T) {
	f := fixture(t)
	alpha, _ := f.create(t, "alpha")
	beta, _ := f.create(t, "beta")
	lock, err := f.store.InstanceLock(context.Background(), alpha.Identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := f.manager.Stop(context.Background(), beta.Identity.Name); err != nil {
		t.Fatal("another VM was blocked by global lock:", err)
	}
	source := filepath.Join(f.root, "module")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "default.nix"), []byte("{ ... }: {}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.generations.modules.Add(context.Background(), "custom", source); err != nil {
		t.Fatal("module registry was blocked by VM lock:", err)
	}
	if err := f.manager.Stop(context.Background(), alpha.Identity.Name); !errors.Is(err, state.ErrLockBusy) {
		t.Fatalf("same VM did not respect operation lock: %v", err)
	}
}

func TestMissingBackendCanBeListedAndDeleted(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	clear(f.backend.instances)
	infos, err := f.manager.FetchAll(context.Background())
	if err != nil || len(infos) != 1 || infos[0].BackendStatus != nil {
		t.Fatalf("missing backend not visible: %+v %v", infos, err)
	}
	if _, err = f.manager.Delete(context.Background(), instance.Identity.Name, false, true); err != nil {
		t.Fatal("missing backend blocked deletion:", err)
	}
	infos, err = f.manager.FetchAll(context.Background())
	if err != nil || len(infos) != 0 {
		t.Fatalf("deleted records remain: %+v %v", infos, err)
	}
}

func TestListShowsInterruptedWithoutChangingPersistentState(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	instance.Status = domain.Updating
	if err := f.store.Save(instance); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(f.instanceDirectory(t, instance.Identity.Name), "instance.json")
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	infos, err := f.manager.FetchAll(context.Background())
	if err != nil || len(infos) != 1 || infos[0].OperationStatus == nil || *infos[0].OperationStatus != domain.Interrupted || infos[0].BackendStatus == nil || *infos[0].BackendStatus != lima.Running {
		t.Fatalf("abandoned operation not represented: %+v %v", infos, err)
	}
	after, err := os.ReadFile(record)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("list changed saved record: %s %v", after, err)
	}
	lock, err := f.store.InstanceLock(context.Background(), instance.Identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err = lock.Close(); err != nil {
			t.Error(err)
		}
	}()
	infos, err = f.manager.FetchAll(context.Background())
	if err != nil || len(infos) != 1 || infos[0].OperationStatus == nil || *infos[0].OperationStatus != domain.Updating {
		t.Fatalf("active operation misreported as interrupted: %+v %v", infos, err)
	}
}

func TestShellPreservesArgumentsAndChildExitStatus(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	f.backend.shellExit = 7
	code, err := f.manager.Shell(context.Background(), instance.Identity.Name, []string{"sh", "-c", "exit 7"})
	if err != nil || code != 7 {
		t.Fatalf("child exit status changed: %d %v", code, err)
	}
	call := f.backend.calls[len(f.backend.calls)-1]
	if !reflect.DeepEqual(call.Arguments[len(call.Arguments)-3:], []string{"sh", "-c", "exit 7"}) {
		t.Fatalf("shell arguments changed: %+v", call.Arguments)
	}
	if err := f.manager.Stop(context.Background(), instance.Identity.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Shell(context.Background(), instance.Identity.Name, nil); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("entered a stopped VM: %v", err)
	}
}

func TestShellUsesTheGenerationThemeOnlyForDirectLogin(t *testing.T) {
	f := fixture(t)
	ctx := t.Context()
	cfg := f.configuration("sandbox")
	cfg.Theme.Name = "solarized-light"
	instance, err := f.manager.Create(ctx, f.writeConfig(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	generation, err := f.store.GenerationDir(instance)
	if err != nil {
		t.Fatal(err)
	}
	paletteFile := filepath.Join(generation, "flake", "modules", "lmx", "_shared", "terminal-palettes.toml")
	if err = os.Remove(paletteFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	check := func(shell func(context.Context, domain.VMName, []string) (int, error), command []string, want terminal.Colors) {
		t.Helper()
		if code, err := shell(ctx, instance.Identity.Name, command); err != nil || code != 0 {
			t.Fatalf("unexpected shell result: %d %v", code, err)
		}
		if f.backend.shellColors != want {
			t.Fatalf("expected generation colors %+v, got %+v", want, f.backend.shellColors)
		}
	}
	legacy := terminal.Colors{Foreground: "#586e75", Background: "#fdf6e3"}
	check(f.manager.Shell, nil, legacy)

	want := legacy
	want.Palette = [terminal.PaletteSize]string{
		"#000000", "#010101", "#020202", "#030303",
		"#040404", "#050505", "#060606", "#070707",
		"#080808", "#090909", "#0a0a0a", "#0b0b0b",
		"#0c0c0c", "#0d0d0d", "#0e0e0e", "#0f0f0f",
	}
	row, err := json.Marshal(want.Palette)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(paletteFile, fmt.Appendf(nil, "solarized-light = %s\n", row), 0o600); err != nil {
		t.Fatal(err)
	}
	check(f.manager.Shell, nil, want)
	check(f.manager.ShellWithAgent, nil, want)
	check(f.manager.Shell, []string{"limanix-session", "main"}, terminal.Colors{})
	check(f.manager.ShellWithAgent, []string{"true"}, terminal.Colors{})

	if err = os.WriteFile(paletteFile, []byte("solarized-light = []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	logger := logrus.StandardLogger()
	previousOutput := logger.Out
	logger.SetOutput(&diagnostics)
	t.Cleanup(func() { logger.SetOutput(previousOutput) })
	check(f.manager.Shell, nil, terminal.Colors{})
	if !strings.Contains(diagnostics.String(), "must define 16 indexed colors") {
		t.Fatalf("missing diagnostic for invalid palette: %s", &diagnostics)
	}
}

func TestShellWithAgentUsesDevelopmentUserAndUnwrappedCommand(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	f.backend.shellExit = 7
	command := []string{"printf", "%s", "a b"}

	code, err := f.manager.ShellWithAgent(context.Background(), instance.Identity.Name, command)
	if err != nil || code != 7 {
		t.Fatalf("child exit status changed: %d %v", code, err)
	}
	call := f.backend.calls[len(f.backend.calls)-1]
	want := append([]string{string(instance.Identity.Username)}, command...)
	if call.Operation != "shell_with_agent" || call.Name != instance.Identity.LimaName() || !slices.Equal(call.Arguments, want) {
		t.Fatalf("direct shell not called with %q: %+v", want, call)
	}
}

func TestDoctorAsksNoGuestOfAStoppedOrBusyVM(t *testing.T) {
	f := fixture(t)
	instance, _ := f.create(t, "sandbox")
	if err := f.manager.Stop(context.Background(), "sandbox"); err != nil {
		t.Fatal(err)
	}
	calls := len(f.backend.calls)

	report, err := f.manager.Doctor(context.Background(), "sandbox")
	want := []guest.Check{{Check: "vm", Status: guest.CheckFailed, Message: "The VM is stopped.", Hint: "Run limanix start sandbox."}}
	if err != nil || !reflect.DeepEqual(report.Checks, want) || !report.Failed() {
		t.Fatalf("doctor: %+v %v", report, err)
	}

	// An update that holds the VM starts it itself.
	instance.Status = domain.Updating
	if err := f.store.Save(instance); err != nil {
		t.Fatal(err)
	}
	lock, err := f.store.InstanceLock(context.Background(), "sandbox")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	}()
	report, err = f.manager.Doctor(context.Background(), "sandbox")
	want = []guest.Check{{Check: "vm", Status: guest.CheckWarning, Message: "Another limanix command is updating the VM.", Hint: "Wait for it to finish, then check again."}}
	if err != nil || !reflect.DeepEqual(report.Checks, want) || report.Failed() {
		t.Fatalf("doctor during an update: %+v %v", report, err)
	}
	if slices.ContainsFunc(f.backend.calls[calls:], func(call backendCall) bool { return call.Operation == "run" }) {
		t.Fatalf("asked the guest: %+v", f.backend.calls[calls:])
	}
	if _, err := f.manager.Doctor(context.Background(), "unknown"); err == nil {
		t.Fatal("doctor of an unknown VM succeeded")
	}
}

func TestDoctorAddsTheGuestChecksAfterTheHosts(t *testing.T) {
	f := fixture(t)
	f.create(t, "sandbox")
	owner := guest.Check{Check: "owner", Status: guest.CheckFailed, Message: "lmxd does not answer.", Hint: "Check systemctl status lmx.socket lmx.service and journalctl -u lmx."}
	answer, err := json.Marshal(map[string]any{"contract": 1, "ok": true, "data": map[string]any{"checks": []guest.Check{owner}}})
	if err != nil {
		t.Fatal(err)
	}
	f.backend.checks = string(answer)

	report, err := f.manager.Doctor(context.Background(), "sandbox")
	want := []guest.Check{
		{Check: "vm", Status: guest.CheckOK, Message: "Running; the last create or update completed."},
		{Check: "address", Status: guest.CheckOK, Message: "The guest has 192.0.2.10 on the shared network."},
		owner,
	}
	if err != nil || report.Name != "sandbox" || !reflect.DeepEqual(report.Checks, want) || !report.Failed() {
		t.Fatalf("doctor: %+v %v", report, err)
	}

	f.backend.checks = ""
	report, err = f.manager.Doctor(context.Background(), "sandbox")
	silent := guest.Check{Check: "guest", Status: guest.CheckFailed, Message: "lmx gave no answer of the host contract", Hint: "Check guest access with limanix shell sandbox -- true."}
	if err != nil || len(report.Checks) != 3 || report.Checks[2] != silent {
		t.Fatalf("a guest without an answer: %+v %v", report, err)
	}
}

func TestNetworkCheckConnectsToATCPPortFromTheMac(t *testing.T) {
	f := fixture(t)
	f.create(t, "sandbox")
	f.backend.checks = `{"contract":1,"ok":true,"data":{"port":8080,"protocol":"tcp","checks":[{"check":"listener","status":"ok","message":"TCP 8080 listens on 0.0.0.0."}]}}`
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	for _, test := range []struct {
		name     string
		protocol Protocol
		refused  error
		want     guest.Check
	}{
		{"connected", TCP, nil, guest.Check{Check: "connect", Status: guest.CheckOK, Message: "Connected to 192.0.2.10:8080 from the Mac."}},
		{"refused", TCP, refused, guest.Check{
			Check: "connect", Status: guest.CheckFailed, Message: "Cannot connect to 192.0.2.10:8080 from the Mac: connection refused.",
			Hint: "The guest checks passed; check a VPN, a firewall, or the Local Network permission of your terminal app.",
		}},
		{"udp", UDP, nil, guest.Check{Check: "listener", Status: guest.CheckOK, Message: "TCP 8080 listens on 0.0.0.0."}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var dialed []string
			f.manager.dial = func(_ context.Context, network, address string) (net.Conn, error) {
				dialed = append(dialed, network+" "+address)
				if test.refused != nil {
					return nil, test.refused
				}
				client, server := net.Pipe()
				return client, server.Close()
			}

			report, err := f.manager.NetworkCheck(context.Background(), "sandbox", 8080, test.protocol)
			if err != nil || report.Port != 8080 || report.Protocol != test.protocol || len(report.Checks) == 0 || report.Checks[len(report.Checks)-1] != test.want {
				t.Fatalf("network check: %+v %v", report, err)
			}
			if test.protocol == UDP && (len(dialed) != 0 || !strings.HasSuffix(strings.Join(f.backend.calls[len(f.backend.calls)-1].Arguments, " "), "--udp --json")) {
				t.Fatalf("UDP check: dialed %q, calls %+v", dialed, f.backend.calls)
			}
			if test.protocol == TCP && !reflect.DeepEqual(dialed, []string{"tcp 192.0.2.10:8080"}) {
				t.Fatalf("dialed %q", dialed)
			}
		})
	}
}

type testHomes struct {
	create func(domain.Identity) (string, error)
	remove func(domain.Identity) error
}

func (h *testHomes) Create(identity domain.Identity) (string, error) {
	if h.create != nil {
		return h.create(identity)
	}
	return (&managedhome.Manager{}).Create(identity)
}

func (h *testHomes) Remove(identity domain.Identity) error {
	if h.remove != nil {
		return h.remove(identity)
	}
	return (&managedhome.Manager{}).Remove(identity)
}

func (h *testHomes) Size(ctx context.Context, identity domain.Identity) (int64, error) {
	return (&managedhome.Manager{}).Size(ctx, identity)
}

type testBackend interface {
	Backend
	guest.Client
}

func testManager(t *testing.T, store *state.Store, backend testBackend) *Manager {
	t.Helper()
	metadata, err := nixos.SystemModules()
	if err != nil {
		t.Fatal(err)
	}
	themes, err := nixos.SystemThemes()
	if err != nil {
		t.Fatal(err)
	}

	return New(Dependencies{
		Store:   store,
		Backend: backend,
		Modules: modules.NewRegistry(store, metadata, themes),
		Homes:   &testHomes{},
		Guest:   guest.New(backend),
		HostUID: 501,
	})
}
