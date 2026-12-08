package guest

import (
	"context"
	"io"
	"log"
	"os"

	"github.com/limanix/client/internal/terminal"
)

// Client provides the SSH connections used for guest operations.
type Client interface {
	Run(context.Context, string, []string, bool) (string, error)
	Stream(context.Context, string, []string, io.Writer) error
	Shell(context.Context, string, []string, terminal.Colors) (int, error)
	ShellWithAgent(context.Context, string, string, []string, terminal.Colors) (int, error)
}

// Guest uses a management connection to provision and access the regular guest account.
type Guest struct {
	// Stderr receives build output; standard output is reserved for results.
	Stderr io.Writer

	// Warn receives problems that do not stop an apply, such as a nearly full disk.
	Warn func(string, ...any)

	client Client
}

// New binds guest operations to the supplied management connection.
func New(client Client) *Guest {
	return &Guest{
		Stderr: os.Stderr,
		Warn:   log.New(os.Stderr, "limanix: warning: ", 0).Printf,
		client: client,
	}
}
