//go:build linux

package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/telekom/BOOTy/pkg/config"
)

const abConfirmHelper = "booty-ab-confirm"

// abConfirmService has private mounts: booty-ab-confirm mounts the ESP and
// the root a second time. It does not wait for the network or the kubelet,
// because its timeout must also end when they never come.
const abConfirmService = `[Unit]
Description=Confirm the running A/B slot
After=local-fs.target

[Service]
Type=exec
PrivateMounts=yes
ExecStart=/usr/local/libexec/booty-ab-confirm --stable %ds --timeout %ds
Restart=on-failure
RestartSec=10s

[Install]
WantedBy=multi-user.target
`

// errNoABConfirm is the refusal of AB_CONFIRM.
var errNoABConfirm = errors.New("AB_CONFIRM needs the service booty-ab-confirm in the ramdisk and the boot loader configuration of BOOTy on the EFI system partition")

// checkABConfirm runs before the disk changes, because the slim and micro
// flavors have neither the service nor the unsigned loader. A new installation
// without that one could use grub-install, and that GRUB does not read the slot
// selection.
func (o *Orchestrator) checkABConfirm() error {
	ab := o.cfg.Provision.AB.WithDefaults()
	if !o.isABImageMode() || ab.Confirm == "" {
		return nil
	}
	parts := []string{targetHelperAsset(abConfirmHelper)}
	if !ab.PreserveExisting { // for an upgrade, pointFirmwareToActiveSlot looks at the loader
		loader, err := efiRemovableLoaderName(runtime.GOARCH)
		if err != nil {
			return err
		}
		parts = append(parts, filepath.Join(efiFallbackAssetDirectory, loader))
	}
	for _, path := range parts {
		if _, err := os.Stat(path); err != nil {
			return &PermanentError{Err: fmt.Errorf("%w: %w", errNoABConfirm, err)}
		}
	}
	return nil
}

// abPanicParam makes a new slot that panics return to the active one. It is ""
// outside of A/B
// mode and when params has its own value.
func abPanicParam(cfg *config.MachineConfig, params string) string {
	if cfg == nil || cfg.Provision.AB.Confirm == "" ||
		!strings.EqualFold(strings.TrimSpace(cfg.Provision.Image.Mode), config.ImageModeAB) ||
		slices.ContainsFunc(strings.Fields(params), func(p string) bool { return strings.HasPrefix(p, "panic=") }) {
		return ""
	}
	return " panic=60"
}

// installABConfirm installs the service that confirms the slot
// (pkg/abconfirm) into the new slot.
func (o *Orchestrator) installABConfirm(_ context.Context) error {
	ab := o.cfg.Provision.AB.WithDefaults()
	if !o.isABImageMode() || ab.Confirm == "" {
		return nil
	}
	if err := o.config.installTargetHelper(abConfirmHelper); err != nil {
		return err
	}
	return o.config.enableTargetUnit("booty-ab-confirm.service",
		fmt.Sprintf(abConfirmService, ab.ConfirmStableSeconds, ab.ConfirmTimeoutSeconds))
}
