package vmruntime

import (
	"context"
	"io"
	"net"
)

const LeftoverLabel = "myrunner"

const EgressProxyInVM = "http://127.0.0.1:3128"

type Spec struct {
	Name       string
	CPUs       int
	MemoryMiB  int
	Docker     bool
	DialEgress func() (net.Conn, error)
}

type VM struct {
	Name string
}

type Result struct {
	ExitCode int
	Output   string
}

type Runtime interface {
	Create(ctx context.Context, spec Spec) (VM, error)
	Run(ctx context.Context, vm VM, stdin io.Reader, argv ...string) (Result, error)
	Destroy(ctx context.Context, vm VM) error
	Leftovers(ctx context.Context) ([]VM, error)
	Prune(ctx context.Context, owns func(vmName string) bool) error
	HostFreeBytes(ctx context.Context) (int64, error)
}
