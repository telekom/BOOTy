//go:build linux

package provision

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

const (
	abKubeletConfig = "etc/kubernetes/kubelet.conf"
	// abNodeJoined tells the join command of the machine that this slot
	// already has the kubelet identity of the node.
	abNodeJoined = "etc/booty/ab-node-joined"
	// cloud-init sees a new instance in a new slot and then deletes the SSH
	// host keys by default.
	abCloudInitConfig = "etc/cloud/cloud.cfg.d/99-booty-ab-identity.cfg"
)

var errIdentityLink = errors.New("it is a link, which BOOTy cannot copy")

// abKubeletPaths are the access of the kubelet to the cluster and its
// configuration from kubeadm join. Static pod manifests are not here: they
// belong to the image or to the configuration of the machine, and an old one
// would replace or bring back what the new image changed.
var abKubeletPaths = []string{
	abKubeletConfig,
	"etc/kubernetes/pki",
	"var/lib/kubelet/pki",
	"var/lib/kubelet/config.yaml",
	"var/lib/kubelet/kubeadm-flags.env",
}

// keepABNodeIdentity copies the identity of the node from the active slot into
// the new one, so the node does not join the cluster again. It runs before
// the steps that write the files of the machine, so those win.
func (o *Orchestrator) keepABNodeIdentity(ctx context.Context) error {
	if !o.isABImageMode() {
		return nil
	}
	// The image can come from a node.
	marker := filepath.Join(o.config.rootDir, abNodeJoined)
	if err := ensureTargetParentWithinRoot(o.config.rootDir, filepath.Dir(marker)); err != nil {
		return fmt.Errorf("marker of a joined node: %w", err)
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the marker of a joined node: %w", err)
	}
	ab := o.cfg.Provision.AB
	if !ab.PreserveExisting || ab.Confirm == "" {
		return nil
	}
	device, err := o.activeSlotDevice()
	if err != nil {
		return err
	}
	return o.withReadOnlyPartition(ctx, device, func(active string) error {
		return o.config.copyNodeIdentity(ctx, active)
	})
}

// copyNodeIdentity copies the identity from the root file system active. It
// writes the marker last. Without a kubelet.conf the new slot must join, and
// kubeadm join refuses files of an earlier join such as pki/ca.crt, so only the
// machine ID and the SSH host keys are copied. A kubelet.conf that is empty or a
// link counts as missing: the target of a link can be outside of the copied files.
func (c *Configurator) copyNodeIdentity(ctx context.Context, active string) error {
	if err := c.copyIdentityPath(ctx, active, "etc/machine-id"); err != nil {
		return err
	}
	if err := c.copySSHHostKeys(ctx, active); err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Join(active, abKubeletConfig))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat kubelet.conf: %w", err)
	}
	if joined := err == nil && info.Mode().IsRegular() && info.Size() > 0; !joined {
		slog.Warn("the active A/B slot has no usable kubelet.conf, the new slot must join the cluster")
		return nil
	}
	for _, rel := range abKubeletPaths {
		if err := c.copyIdentityPath(ctx, active, rel); err != nil {
			return err
		}
	}
	if err := writeTargetRootFile(c.rootDir, filepath.Join(c.rootDir, abNodeJoined), nil); err != nil {
		return fmt.Errorf("write the marker of a joined node: %w", err)
	}
	slog.Info("copied the identity of the node from the active A/B slot")
	return nil
}

// copySSHHostKeys replaces all host keys of the image: sshd would also offer
// one that the active slot does not have.
func (c *Configurator) copySSHHostKeys(ctx context.Context, active string) error {
	keys, err := filepath.Glob(filepath.Join(active, "etc", "ssh", "ssh_host_*"))
	if err != nil || len(keys) == 0 {
		return err //nolint:wrapcheck // the pattern is valid
	}
	if err := ensureTargetParentWithinRoot(c.rootDir, filepath.Join(c.rootDir, "etc", "ssh")); err != nil {
		return fmt.Errorf("SSH host keys: %w", err)
	}
	old, err := filepath.Glob(filepath.Join(c.rootDir, "etc", "ssh", "ssh_host_*"))
	if err != nil {
		return err //nolint:wrapcheck // the pattern is valid
	}
	for _, path := range old {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove the SSH host key of the image: %w", err)
		}
	}
	for _, path := range keys {
		if err := c.copyIdentityPath(ctx, active, filepath.Join("etc", "ssh", filepath.Base(path))); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(c.rootDir, "etc", "cloud")); err != nil {
		return nil //nolint:nilerr // no cloud-init in the image
	}
	return writeTargetRootFile(c.rootDir, filepath.Join(c.rootDir, abCloudInitConfig), []byte("ssh_deletekeys: false\n"))
}

// copyIdentityPath copies a file, or a directory with its content, and keeps
// owners, modes and the links in the directory. The active slot need not have
// it. When rel itself is a link, a copy of the link would silently give the new
// slot another identity, so that is an error.
func (c *Configurator) copyIdentityPath(ctx context.Context, active, rel string) error {
	src, dst := filepath.Join(active, rel), filepath.Join(c.rootDir, rel)
	// A link above the file could lead out of the slot, also to a place without it.
	for _, dir := range []struct{ root, path string }{{active, src}, {c.rootDir, dst}} {
		if err := ensureTargetParentWithinRoot(dir.root, filepath.Dir(dir.path)); err != nil {
			return fmt.Errorf("copy %s from the active slot: %w", rel, err)
		}
	}
	info, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s in the active slot: %w", rel, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("copy %s from the active slot: %w", rel, errIdentityLink)
	}
	// Nothing of the image stays: a link there could lead the copy into the
	// ramdisk, and it could have keys of another node.
	if err = os.RemoveAll(dst); err == nil {
		if info.IsDir() {
			err = copyTreeWithSymlinks(ctx, src, dst)
		} else {
			_, _, err = copySeedEntry(ctx, src, dst, fs.FileInfoToDirEntry(info))
		}
	}
	if err != nil {
		return fmt.Errorf("copy %s from the active slot: %w", rel, err)
	}
	return nil
}
