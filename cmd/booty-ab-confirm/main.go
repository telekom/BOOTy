//go:build linux

// booty-ab-confirm runs in the installed OS of an A/B host with
// AB_CONFIRM=node-ready. See pkg/abconfirm and docs/ab-partitioning.md.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"time"

	"golang.org/x/sys/unix"

	"github.com/telekom/BOOTy/pkg/abconfirm"
)

func main() {
	kubeconfig := flag.String("kubeconfig", "/etc/kubernetes/kubelet.conf", "kubeconfig of the kubelet")
	stable := flag.Duration("stable", 2*time.Minute, "how long the Node must be healthy without a break")
	timeout := flag.Duration("timeout", 15*time.Minute, "time after the start of the kernel until a slot that is not healthy gives up")
	interval := flag.Duration("interval", 5*time.Second, "time between two checks")
	dir := flag.String("dir", "/run/booty/ab-confirm", "directory for the private mounts")
	flag.Parse()

	var up unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &up); err != nil {
		slog.Warn("read the uptime", "error", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), unix.SIGTERM, unix.SIGINT)
	defer stop()
	service := &abconfirm.Service{
		Host:   &abconfirm.LinuxHost{Dir: *dir},
		Node:   &abconfirm.KubeletNode{Kubeconfig: *kubeconfig},
		Stable: *stable, Timeout: *timeout, Interval: *interval, Uptime: time.Duration(up.Nano()),
	}
	if err := service.Run(ctx); err != nil && ctx.Err() == nil {
		slog.Error("booty-ab-confirm failed", "error", err)
		os.Exit(1) //nolint:gocritic // the signal handler ends with the process
	}
}
