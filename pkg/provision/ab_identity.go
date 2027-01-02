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
	"slices"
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

// errNodeNotKept is the refusal of an upgrade that could not keep the node.
var errNodeNotKept = errors.New("an A/B upgrade with AB_CONFIRM cannot keep this node")

// controlPlaneFiles are on a control plane node. Its new slot would have no
// etcd and no API server, but could become Ready and be confirmed.
var controlPlaneFiles = []string{
	"etc/kubernetes/manifests/etcd.yaml",
	"etc/kubernetes/manifests/kube-apiserver.yaml",
	"var/lib/etcd/member",
}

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
	return o.withKeptNode(ctx, func(active string) error { return o.config.copyNodeIdentity(ctx, active) })
}

// checkABNodeIdentity refuses a node that keep-ab-node-identity cannot keep. It
// runs before the upgrade changes the disk.
func (o *Orchestrator) checkABNodeIdentity(ctx context.Context) error {
	return o.withKeptNode(ctx, func(active string) error {
		root, err := os.OpenRoot(active)
		if err != nil {
			return fmt.Errorf("open the active slot: %w", err)
		}
		defer func() { _ = root.Close() }()
		for _, rel := range controlPlaneFiles {
			_, err := root.Stat(rel)
			if err == nil {
				return &PermanentError{Err: fmt.Errorf("%w: it is a control plane node, the active slot has /%s", errNodeNotKept, rel)}
			}
			if !errors.Is(err, fs.ErrNotExist) { // also a link that leads out of the slot
				return &PermanentError{Err: fmt.Errorf("%w: look for a control plane node: %w", errNodeNotKept, err)}
			}
		}
		_, _, err = identityPaths(active)
		return err
	})
}

// withKeptNode runs f with the active slot, mounted read-only, in an upgrade
// that keeps the node.
func (o *Orchestrator) withKeptNode(ctx context.Context, f func(active string) error) error {
	ab := o.cfg.Provision.AB
	if !o.isABImageMode() || !ab.PreserveExisting || ab.Confirm == "" {
		return nil
	}
	device, err := o.activeSlotDevice()
	if err != nil {
		return err
	}
	return o.withReadOnlyPartition(ctx, device, f)
}

// identityPaths returns what the new slot gets from the root file system active,
// and whether the node joined. Without a kubelet.conf the new slot must join,
// and kubeadm join refuses files of an earlier join such as pki/ca.crt, so only
// the machine ID and the SSH host keys are in the list. A kubelet.conf that is
// empty or a link counts as missing.
//
// It refuses any other link: a copy of the link, or a directory link out of the
// slot, would silently give the new slot another identity.
func identityPaths(active string) (paths []string, joined bool, err error) {
	for _, dir := range []string{"etc/ssh", "etc/kubernetes"} {
		if err := refuseIdentityLink(active, dir); err != nil {
			return nil, false, err
		}
	}
	keys, err := filepath.Glob(filepath.Join(active, "etc", "ssh", "ssh_host_*"))
	if err != nil {
		return nil, false, err //nolint:wrapcheck // the pattern is valid
	}
	paths = []string{"etc/machine-id"}
	for _, key := range keys {
		paths = append(paths, filepath.Join("etc", "ssh", filepath.Base(key)))
	}
	info, err := os.Lstat(filepath.Join(active, abKubeletConfig))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, fmt.Errorf("stat kubelet.conf: %w", err)
	}
	if joined = err == nil && info.Mode().IsRegular() && info.Size() > 0; joined {
		paths = append(paths, abKubeletPaths...)
	}
	for _, rel := range paths {
		if err := refuseIdentityLink(active, rel); err != nil {
			return nil, false, err
		}
	}
	return paths, joined, nil
}

// refuseIdentityLink fails when rel is a link, or is below a link that leads
// out of the slot, also to a place without it.
func refuseIdentityLink(active, rel string) error {
	path := filepath.Join(active, rel)
	if err := ensureTargetParentWithinRoot(active, filepath.Dir(path)); err != nil {
		return &PermanentError{Err: fmt.Errorf("%w: /%s: %w", errNodeNotKept, rel, err)}
	}
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat %s in the active slot: %w", rel, err)
	}
	if err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return &PermanentError{Err: fmt.Errorf("%w: /%s in the active slot is a link, which BOOTy cannot copy", errNodeNotKept, rel)}
	}
	return nil
}

// copyNodeIdentity copies the identity from the root file system active. It
// writes the marker last.
func (c *Configurator) copyNodeIdentity(ctx context.Context, active string) error {
	paths, joined, err := identityPaths(active)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(paths, func(rel string) bool { return filepath.Dir(rel) == "etc/ssh" }) {
		if err := c.prepareSSHHostKeys(); err != nil {
			return err
		}
	}
	for _, rel := range paths {
		if err := c.copyIdentityPath(ctx, active, rel); err != nil {
			return err
		}
	}
	if !joined {
		slog.Warn("the active A/B slot has no usable kubelet.conf, the new slot must join the cluster")
		return nil
	}
	if err := writeTargetRootFile(c.rootDir, filepath.Join(c.rootDir, abNodeJoined), nil); err != nil {
		return fmt.Errorf("write the marker of a joined node: %w", err)
	}
	slog.Info("copied the identity of the node from the active A/B slot")
	return nil
}

// prepareSSHHostKeys removes all host keys of the image: sshd would also offer
// one that the active slot does not have. It keeps cloud-init from deleting the
// copied ones.
func (c *Configurator) prepareSSHHostKeys() error {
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
	if _, err := os.Stat(filepath.Join(c.rootDir, "etc", "cloud")); err != nil {
		return nil //nolint:nilerr // no cloud-init in the image
	}
	return writeTargetRootFile(c.rootDir, filepath.Join(c.rootDir, abCloudInitConfig), []byte("ssh_deletekeys: false\n"))
}

// copyIdentityPath copies a file, or a directory with its content, and keeps
// owners, modes and the links in the directory. The active slot need not have
// it. identityPaths checked the source.
func (c *Configurator) copyIdentityPath(ctx context.Context, active, rel string) error {
	src, dst := filepath.Join(active, rel), filepath.Join(c.rootDir, rel)
	// A link of the image above the file could lead out of the slot.
	if err := ensureTargetParentWithinRoot(c.rootDir, filepath.Dir(dst)); err != nil {
		return fmt.Errorf("copy %s from the active slot: %w", rel, err)
	}
	info, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s in the active slot: %w", rel, err)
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
