package vm

import (
	"context"
	"io"
	"reflect"

	"github.com/limanix/client/internal/config"
	"github.com/limanix/client/internal/domain"
	"github.com/limanix/client/internal/guest"
	"github.com/limanix/client/internal/lima"
	"github.com/limanix/client/internal/modules"
	"github.com/limanix/client/internal/state"
	"github.com/limanix/client/internal/terminal"
	"golang.org/x/crypto/ssh"
)

// Backend is the VM lifecycle contract implemented by the Lima adapter.
type Backend interface {
	Preflight(context.Context, config.Config) error
	Fetch(context.Context, string) (lima.Instance, error)
	FetchAll(context.Context) ([]lima.Instance, error)
	Validate(context.Context, string) error
	Create(context.Context, string, string) error
	Start(context.Context, string) error
	Stop(context.Context, string) error
	Delete(context.Context, string, bool) error
	PruneImages(context.Context) error
	Edit(context.Context, string, string) error
	UserKey(context.Context) (lima.UserKey, error)
	Dial(context.Context, string) (*ssh.Client, error)
}

// Store owns persisted VM records, operation locks and input-generation paths.
type Store interface {
	Save(domain.Instance) error
	Load(domain.VMName) (domain.Instance, error)
	LoadIdentity(domain.VMName) (domain.Identity, error)
	Fetch(domain.VMName) (state.Entry, error)
	FetchAll() ([]state.Entry, error)

	// InstanceLock returns a non-nil lock on success and a nil interface on failure.
	InstanceLock(context.Context, domain.VMName) (io.Closer, error)
	PortLock(context.Context, int) (io.Closer, error)

	RequireAbsent(domain.VMName) error
	Remove(domain.VMName) error
	RecordPath(domain.VMName) (string, error)
	GenerationDir(domain.Instance) (string, error)
	PreserveHome(domain.Identity) (string, error)
	ForgetHome(domain.Identity) error
	KeptHomes() ([]string, error)
	KeptHome(string) (domain.Identity, error)
}

// Homes manages the exact home allocation described by a persisted identity.
type Homes interface {
	Create(domain.Identity) (string, error)
	Remove(domain.Identity) error
	Size(context.Context, domain.Identity) (int64, error)
}

// Guest applies a prepared generation, checks the guest, and opens the development user's session.
type Guest interface {
	Build(context.Context, string, string, domain.Architecture) error
	Converge(context.Context, string, string) error
	Status(context.Context, lima.Instance) guest.Status
	Doctor(context.Context, string) ([]guest.Check, error)
	NetCheck(context.Context, string, uint16, bool) ([]guest.Check, error)
	Shell(context.Context, string, domain.Username, []string, terminal.Colors) (int, error)
	ShellWithAgent(context.Context, string, domain.Username, []string, terminal.Colors) (int, error)
}

// Dependencies contains the host services assembled before constructing a Manager.
type Dependencies struct {
	Modules *modules.Registry
	Backend Backend
	Store   Store
	Homes   Homes
	Guest   Guest
	HostUID int

	// SSHConfig is the file of SSH settings for editors on the Mac; empty writes none.
	SSHConfig string
}

func missingDependency(dependency any) bool {
	if dependency == nil {
		return true
	}

	value := reflect.ValueOf(dependency)

	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}
