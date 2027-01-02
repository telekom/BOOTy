//go:build linux

package sriov

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// mlx5NIC models the permanent SR-IOV parameters of one ConnectX adapter
// like drivers/net/ethernet/mellanox/mlx5/core/lib/nv_param.c (Linux 6.18):
// every set switches the adapter to values per PF, enable_sriov also turns
// the shared SRIOV_EN on, and the set needs the per-PF capability, but the
// get works without it.
type mlx5NIC struct {
	shared       mlx5VFs
	perPF        bool
	pf           map[string]*mlx5VFs // by PCI address
	perPFSupport bool
	maxVFs       uint32
	compress     string
	sets         []string
	setErr       map[string]error // by "address name"
	setFails     map[string]int   // the next n sets fail with EIO
	readFails    bool             // register reads fail, also inside a set
}

type mlx5VFs struct {
	enabled bool
	total   uint32
}

// newMlx5NIC is a dual-port adapter with shared values; the values per PF
// were never set.
func newMlx5NIC() *mlx5NIC {
	return &mlx5NIC{shared: mlx5VFs{true, 8}, perPFSupport: true, maxVFs: 127, compress: "balanced",
		pf: map[string]*mlx5VFs{"0000:3b:00.0": {}, "0000:3b:00.1": {}}, setErr: map[string]error{}, setFails: map[string]int{}}
}

func (n *mlx5NIC) stored(addr string) mlx5VFs {
	if !n.perPF {
		return n.shared
	}
	v := *n.pf[addr]
	v.enabled = v.enabled && n.shared.enabled
	return v
}

func (n *mlx5NIC) get(_, addr, name string) (*netlink.DevlinkParam, error) {
	perm := func(typ uint8, v any) (*netlink.DevlinkParam, error) {
		return param(name, typ, netlink.DevlinkParamValue{Data: v, CMODE: nl.DEVLINK_PARAM_CMODE_PERMANENT}), nil
	}
	if n.pf[addr] == nil {
		return nil, unix.ENODEV
	}
	if n.readFails {
		return nil, unix.EOPNOTSUPP
	}
	switch name {
	case "enable_sriov":
		return perm(nl.DEVLINK_PARAM_TYPE_BOOL, n.stored(addr).enabled)
	case "total_vfs":
		return perm(nl.DEVLINK_PARAM_TYPE_U32, n.stored(addr).total)
	case "cqe_compress_type":
		return perm(nl.DEVLINK_PARAM_TYPE_STRING, n.compress)
	}
	return nil, unix.EINVAL
}

func (n *mlx5NIC) set(_, addr, name string, cmode uint8, value any) error {
	// The kernel validates the value before it looks at the mode.
	if name == "total_vfs" && value.(uint32)&0xffff > n.maxVFs {
		return unix.EINVAL
	}
	if cmode != nl.DEVLINK_PARAM_CMODE_PERMANENT {
		return unix.EOPNOTSUPP
	}
	if n.setFails[addr+" "+name] > 0 {
		n.setFails[addr+" "+name]--
		return unix.EIO
	}
	if err := n.setErr[addr+" "+name]; err != nil {
		return err
	}
	if name == "cqe_compress_type" {
		n.compress = value.(string)
	} else if !n.perPFSupport {
		return unix.EOPNOTSUPP
	} else if n.perPF = true; name == "total_vfs" {
		n.pf[addr].total = value.(uint32)
	} else {
		n.shared.enabled, n.pf[addr].enabled = true, value.(bool)
	}
	n.sets = append(n.sets, fmt.Sprintf("%s %s=%v", strings.TrimPrefix(addr, "0000:3b:00."), name, value))
	return nil
}

func (n *mlx5NIC) backend() *DevlinkParams { return &DevlinkParams{get: n.get, set: n.set} }

func mlx5Ports() (p0, p1 PF) {
	p0, p1 = dualPort()
	p0.Driver, p1.Driver = driverMlx5, driverMlx5
	p0.VendorID, p1.VendorID = "15b3", "15b3"
	p0.SRIOVCapable, p1.SRIOVCapable = true, true
	p0.Devlink, p1.Devlink = &DevlinkInfo{}, &DevlinkInfo{}
	return p0, p1
}

// lockKernel makes the tests see a kernel locked down by Secure Boot.
func lockKernel(t *testing.T) {
	t.Helper()
	delay := restoreRetryDelay
	restoreRetryDelay = 0
	t.Cleanup(func() { restoreRetryDelay = delay })
	orig := lockdownFile
	lockdownFile = lockdownFixture(t, "none [integrity] confidentiality\n")
	t.Cleanup(func() { lockdownFile = orig })
}

// TestMlx5KeepsOtherPort: the first devlink write switches the adapter to
// values per PF. The enable of the port and the settings of the other port
// must survive that.
func TestMlx5KeepsOtherPort(t *testing.T) {
	n := newMlx5NIC()
	p0, _ := mlx5Ports()
	reboot, err := n.backend().Apply(context.Background(), &p0, &FirmwareSettings{MaxVFs: ptr(64)})
	if err != nil || !reboot {
		t.Fatalf("apply %v reboot %v", err, reboot)
	}
	if a, b := n.stored("0000:3b:00.0"), n.stored("0000:3b:00.1"); a != (mlx5VFs{true, 64}) || b != (mlx5VFs{true, 8}) {
		t.Fatalf("port 0 %+v, port 1 %+v", a, b)
	}
	want := []string{"0 enable_sriov=true", "0 total_vfs=64", "1 enable_sriov=true", "1 total_vfs=8"}
	if !reflect.DeepEqual(n.sets, want) {
		t.Fatalf("sets %v, want %v", n.sets, want)
	}
	// In the per-PF mode the other port needs no write any more.
	n.sets = nil
	if _, err := n.backend().Apply(context.Background(), &p0, &FirmwareSettings{SRIOVEnabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"0 enable_sriov=false", "0 total_vfs=64"}; !reflect.DeepEqual(n.sets, want) {
		t.Fatalf("sets %v, want %v", n.sets, want)
	}
}

// TestMlx5Refused: a NIC without VF settings per PF and a limit above the
// device maximum are refused before anything is written, and after a failed
// write both ports have their earlier values.
func TestMlx5Refused(t *testing.T) {
	p0, _ := mlx5Ports()
	change := &FirmwareSettings{SRIOVEnabled: ptr(true), MaxVFs: ptr(64)}

	n := newMlx5NIC()
	n.perPFSupport = false
	if _, err := n.backend().Apply(context.Background(), &p0, change); !errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, ErrFirmwareLockdown) {
		t.Fatalf("no per-PF support without lockdown: %v", err)
	}
	lockKernel(t)
	if _, err := n.backend().Apply(context.Background(), &p0, change); !errors.Is(err, ErrFirmwareLockdown) || len(n.sets) != 0 {
		t.Fatalf("no per-PF support: %v sets %v", err, n.sets)
	}

	for _, limit := range []int{1000, 65600} {
		n = newMlx5NIC()
		if _, err := n.backend().Apply(context.Background(), &p0, &FirmwareSettings{MaxVFs: ptr(limit)}); !errors.Is(err, unix.EINVAL) || len(n.sets) != 0 || n.perPF {
			t.Fatalf("limit %d above the maximum: %v sets %v", limit, err, n.sets)
		}
	}

	n = newMlx5NIC()
	n.setErr["0000:3b:00.0 enable_sriov"] = unix.EIO
	if _, err := n.backend().Apply(context.Background(), &p0, change); !errors.Is(err, unix.EIO) || n.stored("0000:3b:00.1") != (mlx5VFs{true, 8}) {
		t.Fatalf("half write: %v port 1 %+v", err, n.stored("0000:3b:00.1"))
	}

	n = newMlx5NIC()
	n.setFails["0000:3b:00.0 total_vfs"] = 1
	if _, err := n.backend().Apply(context.Background(), &p0, change); !errors.Is(err, unix.EIO) ||
		n.stored("0000:3b:00.0") != (mlx5VFs{true, 8}) || n.stored("0000:3b:00.1") != (mlx5VFs{true, 8}) {
		t.Fatalf("failed limit: %v port 0 %+v port 1 %+v", err, n.stored("0000:3b:00.0"), n.stored("0000:3b:00.1"))
	}

	n = newMlx5NIC()
	n.setErr["0000:3b:00.1 total_vfs"] = unix.EIO
	if _, err := n.backend().Apply(context.Background(), &p0, change); err == nil || !strings.Contains(err.Error(), "keep the VF settings {enabled:true total:8} of port 0000:3b:00.1") {
		t.Fatalf("restore error: %v", err)
	}
}

// TestMlx5ReconcileUnderLockdown: with Secure Boot on, a profile for the VFs
// and the CQE compression goes through devlink, and mstconfig never runs.
func TestMlx5ReconcileUnderLockdown(t *testing.T) {
	lockKernel(t)
	n := newMlx5NIC()
	cmd := &fakeCmd{}
	p0, p1 := mlx5Ports()
	p := Profile{Name: "cx6", Match: Match{VendorID: "15b3"}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{
		SRIOVEnabled: ptr(true), MaxVFs: ptr(64), NVConfig: []Setting{{"CQE_COMPRESSION", "1"}}}}
	res, _, err := runReconcile(t, &Config{Profiles: []Profile{p}}, []PF{p0, p1}, n.backend(), NewMstconfig(cmd))
	if err != nil || !res.Reboot {
		t.Fatalf("%v reboot %v\n%+v", err, res.Reboot, res.Findings)
	}
	if len(cmd.calls) != 0 {
		t.Fatalf("mstconfig ran under lockdown: %v", cmd.calls)
	}
	for _, addr := range []string{p0.PCIAddress, p1.PCIAddress} {
		if n.stored(addr) != (mlx5VFs{true, 64}) {
			t.Fatalf("%s stored %+v", addr, n.stored(addr))
		}
	}
	if n.compress != "aggressive" {
		t.Fatalf("cqe_compress_type %s", n.compress)
	}

	// After the reboot the values are active: nothing to do.
	p0.TotalVFs, p1.TotalVFs, n.sets = 64, 64, nil
	res, _, err = runReconcile(t, &Config{Profiles: []Profile{p}}, []PF{p0, p1}, n.backend(), NewMstconfig(cmd))
	if err != nil || res.Reboot || len(n.sets) != 0 {
		t.Fatalf("second boot: %v reboot %v sets %v", err, res.Reboot, n.sets)
	}
}

// TestLockdownBlocksBeforeFirstWrite: one setting that only mstconfig can
// change fails the run before devlink stores the others, also on another
// adapter.
func TestLockdownBlocksBeforeFirstWrite(t *testing.T) {
	lockKernel(t)
	p0, p1 := mlx5Ports()
	vfs := Profile{Name: "vfs", Match: Match{Interface: p0.Interface}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{MaxVFs: ptr(64)}}
	link := Profile{Name: "link", Match: Match{Interface: p1.Interface}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{LinkType: "ib"}}
	p1.LinkType = "eth"
	flex := vfs
	flex.Firmware.NVConfig = []Setting{{"FLEX_PARSER_PROFILE_ENABLE", "4"}}
	for name, profiles := range map[string][]Profile{"link type of the other port": {vfs, link}, "nvConfig of the same port": {flex}} {
		n := newMlx5NIC()
		cmd := &fakeCmd{err: map[string]error{}, out: map[string]string{}}
		for _, pf := range []PF{p0, p1} {
			cmd.err[queryCmd("mstconfig", pf.PCIAddress)] = errors.New("exit status 3")
		}
		res, _, err := runReconcile(t, &Config{Profiles: profiles}, []PF{p0, p1}, n.backend(), NewMstconfig(cmd))
		if err == nil || !strings.Contains(err.Error(), lockdownCode) || res.Reboot || len(n.sets) != 0 {
			t.Fatalf("%s: %v reboot %v sets %v", name, err, res.Reboot, n.sets)
		}
	}
	// With onDrift warn the profile only reports, so it blocks nothing.
	link.OnDrift = OnDriftWarn
	n := newMlx5NIC()
	cmd := &fakeCmd{err: map[string]error{queryCmd("mstconfig", p1.PCIAddress): errors.New("exit status 3")}}
	if res, _, err := runReconcile(t, &Config{Profiles: []Profile{vfs, link}}, []PF{p0, p1}, n.backend(), NewMstconfig(cmd)); err != nil || !res.Reboot {
		t.Fatalf("warn: %v", err)
	}
}

// TestMlx5CQECompression: the mstconfig spellings map to the devlink values.
func TestMlx5CQECompression(t *testing.T) {
	p0, _ := mlx5Ports()
	for value, want := range map[string]string{"0": "balanced", "1": "aggressive", "Aggressive": "aggressive", "BALANCED": "balanced"} {
		n := newMlx5NIC()
		n.compress = "other"
		s := []Setting{{"CQE_COMPRESSION", value}}
		if r, err := n.backend().Read(context.Background(), &p0, &FirmwareSettings{NVConfig: s}); err != nil || len(r.Unsupported) != 1 {
			t.Fatalf("unknown devlink value: %+v %v", r, err)
		}
		if _, err := n.backend().Apply(context.Background(), &p0, &FirmwareSettings{NVConfig: s}); err != nil || n.compress != want {
			t.Fatalf("%s: %s %v", value, n.compress, err)
		}
		r, err := n.backend().Read(context.Background(), &p0, &FirmwareSettings{NVConfig: s})
		if err != nil || len(r.Values.NVConfig) != 1 || r.Values.NVConfig[0].Value != value {
			t.Fatalf("%s: read back %+v %v", value, r, err)
		}
	}
	for _, bad := range []string{"2", "-1", "fast", ""} {
		n := newMlx5NIC()
		if _, err := n.backend().Apply(context.Background(), &p0, &FirmwareSettings{NVConfig: []Setting{{"CQE_COMPRESSION", bad}}}); err == nil || len(n.sets) != 0 {
			t.Fatalf("value %q: %v", bad, err)
		}
	}
}

// TestDefaultBackendsUnderLockdown: devlink goes first only when mstconfig
// cannot work.
func TestDefaultBackendsUnderLockdown(t *testing.T) {
	lockKernel(t)
	if b := DefaultBackends(slog.Default()); b[0].Name() != "devlink" || b[1].Name() != "mstconfig" {
		t.Fatalf("backends %s, %s", b[0].Name(), b[1].Name())
	}
}

// TestMlx5PlainParams: enable_sriov and total_vfs as plain devlinkParams
// would change the other port, and a bad CQE_COMPRESSION must not leave
// stored VFs behind.
func TestMlx5PlainParams(t *testing.T) {
	n := newMlx5NIC()
	p0, _ := mlx5Ports()
	r, err := n.backend().Read(context.Background(), &p0, &FirmwareSettings{DevlinkParams: []Setting{{"enable_sriov", "true"}, {"total_vfs", "8"}}})
	if err != nil || len(r.Unsupported) != 2 || !strings.Contains(r.Unsupported[0].Reason, "use sriovEnabled and maxVFs") {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := n.backend().Apply(context.Background(), &p0, &FirmwareSettings{MaxVFs: ptr(64),
		NVConfig: []Setting{{"CQE_COMPRESSION", "2"}}}); err == nil || len(n.sets) != 0 {
		t.Fatalf("%v sets %v", err, n.sets)
	}
}

// TestRaiseMaxVFs: only a higher limit is stored, compared with the stored
// value, and SR-IOV stays off where it is off.
func TestRaiseMaxVFs(t *testing.T) {
	lockKernel(t)
	raise := func(n *mlx5NIC, limit int) (bool, error) {
		p0, p1 := mlx5Ports()
		p0.TotalVFs, p1.TotalVFs = 8, 8
		p0.SRIOVCapable, p1.SRIOVCapable = n.shared.enabled, n.shared.enabled
		return RaiseMaxVFs(context.Background(), slog.Default(), []FirmwareBackend{n.backend(), NewMstconfig(&fakeCmd{})}, nil, []PF{p0, p1}, limit)
	}
	n := newMlx5NIC()
	n.shared = mlx5VFs{true, 64} // stored, but not active
	if changed, err := raise(n, 32); err != nil || changed || len(n.sets) != 0 {
		t.Fatalf("stored 64: %v %v sets %v", changed, err, n.sets)
	}
	n = newMlx5NIC()
	n.shared = mlx5VFs{false, 8}
	changed, err := raise(n, 32)
	if err != nil || !changed {
		t.Fatalf("raise: %v %v", changed, err)
	}
	for addr := range n.pf {
		if n.stored(addr) != (mlx5VFs{false, 32}) {
			t.Fatalf("%s %+v", addr, n.stored(addr))
		}
	}
	// Nothing readable: the active limit decides.
	p0, _ := mlx5Ports()
	p0.TotalVFs, p0.Devlink = 32, nil
	cmd := &fakeCmd{err: map[string]error{queryCmd("mstconfig", p0.PCIAddress): errors.New("exit status 3")}}
	for limit, want := range map[int]error{32: nil, 33: ErrFirmwareLockdown} {
		_, err := RaiseMaxVFs(context.Background(), slog.Default(), []FirmwareBackend{NewMstconfig(cmd)}, nil, []PF{p0}, limit)
		if (err != nil) != (want != nil) || (want != nil && !strings.Contains(err.Error(), lockdownCode)) {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}
}

// TestLockdownBlocksWithoutMstconfig: NIC_TOOLS=kernel leaves mstconfig out;
// a setting without a devlink parameter then still stops the run before the
// first write, with the coded reason.
func TestLockdownBlocksWithoutMstconfig(t *testing.T) {
	lockKernel(t)
	p0, _ := mlx5Ports()
	p0.LinkType = "eth"
	for _, fw := range []FirmwareSettings{
		{MaxVFs: ptr(64), LinkType: "ib"},
		{MaxVFs: ptr(64), NVConfig: []Setting{{"FLEX_PARSER_PROFILE_ENABLE", "4"}}}, // unverified: nothing shows the value
	} {
		n := newMlx5NIC()
		p := Profile{Name: "p", Match: Match{VendorID: "15b3"}, OnDrift: OnDriftApply, Firmware: fw}
		_, _, err := runReconcile(t, &Config{NICTools: ToolsKernel, Profiles: []Profile{p}}, []PF{p0}, n.backend(), NewMstconfig(&fakeCmd{}))
		if err == nil || !strings.Contains(err.Error(), lockdownCode) || len(n.sets) != 0 {
			t.Fatalf("%+v: %v sets %v", fw, err, n.sets)
		}
	}
}

// TestDefaultBackendsPortEnable: without lockdown mstconfig owns the VF
// settings, and the stored enable of a port comes from devlink.
func TestDefaultBackendsPortEnable(t *testing.T) {
	b := DefaultBackends(slog.Default())
	for _, i := range []int{0, 1} {
		if m, ok := b[i].(*Mstconfig); !ok || m.portEnable == nil {
			t.Fatalf("backend %d: %s", i, b[i].Name())
		}
	}
}

// TestRaiseAfterHalfWrite: a run that fails between the two writes of a port
// must not make the next run report success with SR-IOV off.
func TestRaiseAfterHalfWrite(t *testing.T) {
	lockKernel(t)
	for _, failing := range []string{"0000:3b:00.0 enable_sriov", "0000:3b:00.0 total_vfs"} {
		n := newMlx5NIC()
		p0, p1 := mlx5Ports()
		raise := func() (bool, error) {
			return RaiseMaxVFs(context.Background(), slog.Default(), []FirmwareBackend{n.backend()}, nil, []PF{p0, p1}, 32)
		}
		n.setErr[failing] = unix.EIO
		if changed, err := raise(); !errors.Is(err, unix.EIO) || !changed {
			t.Fatalf("%s: changed %v, %v", failing, changed, err)
		}
		delete(n.setErr, failing)
		if _, err := raise(); err != nil {
			t.Fatalf("%s, second run: %v", failing, err)
		}
		for addr := range n.pf {
			if n.stored(addr) != (mlx5VFs{true, 32}) {
				t.Errorf("%s: %s stored %+v", failing, addr, n.stored(addr))
			}
		}
	}
}

// TestMlx5FailedRegisterRead: the driver gives EOPNOTSUPP for a failed register
// read too. That is not a NIC without VF settings per port.
func TestMlx5FailedRegisterRead(t *testing.T) {
	lockKernel(t)
	p0, _ := mlx5Ports()
	target := vfState{"true", "64"}

	n := newMlx5NIC()
	d := n.backend()
	d.set = func(string, string, string, uint8, any) error { n.readFails = true; return unix.EOPNOTSUPP }
	if err := d.storeVFs(p0.PCIAddress, &p0, target); !errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, ErrFirmwareLockdown) {
		t.Fatalf("registers not readable: %v", err)
	}

	n = newMlx5NIC()
	n.setErr[p0.PCIAddress+" total_vfs"] = unix.EOPNOTSUPP
	if err := n.backend().storeVFs(p0.PCIAddress, &p0, target); !errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, ErrFirmwareLockdown) {
		t.Fatalf("after the first write: %v", err)
	}

	n = newMlx5NIC()
	d, failed := n.backend(), false
	d.set = func(bus, addr, name string, cmode uint8, v any) error {
		if !failed {
			failed = true
			return unix.EOPNOTSUPP
		}
		return n.set(bus, addr, name, cmode, v)
	}
	if err := d.storeVFs(p0.PCIAddress, &p0, target); err != nil || n.stored(p0.PCIAddress) != (mlx5VFs{true, 64}) {
		t.Fatalf("one failed read: %v %+v", err, n.stored(p0.PCIAddress))
	}
}

// TestMlx5PartialStore: the VFs are stored, then the next parameter fails. The
// run fails, and a retry in the same boot asks for the reboot of both.
func TestMlx5PartialStore(t *testing.T) {
	lockKernel(t)
	n := newMlx5NIC()
	p0, _ := mlx5Ports()
	p0.TotalVFs = 8
	p := Profile{Name: "p", Match: Match{VendorID: "15b3"}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{
		MaxVFs: ptr(64), NVConfig: []Setting{{"CQE_COMPRESSION", "AGGRESSIVE"}}}}
	cfg, j := &Config{Profiles: []Profile{p}}, &Journal{}
	n.setErr[p0.PCIAddress+" cqe_compress_type"] = unix.EIO
	if res, _, err := runReconcileJournal(t, cfg, []PF{p0}, j, n.backend()); err == nil || !res.Reboot {
		t.Fatalf("failed run: %v reboot %v", err, res.Reboot)
	}
	delete(n.setErr, p0.PCIAddress+" cqe_compress_type")
	if res, _, err := runReconcileJournal(t, cfg, []PF{p0}, j, n.backend()); err != nil || !res.Reboot {
		t.Fatalf("retry: %v reboot %v %+v", err, res.Reboot, res.Findings)
	}
}

// TestMlx5SameSettingTwice: CQE_COMPRESSION and cqe_compress_type are one
// setting of the adapter. Both in one profile or on two ports fail without a
// write, with and without lockdown.
func TestMlx5SameSettingTwice(t *testing.T) {
	p0, p1 := mlx5Ports()
	nv := Profile{Name: "nv", Match: Match{Interface: p0.Interface}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{
		NVConfig: []Setting{{"CQE_COMPRESSION", "1"}}}}
	raw := Profile{Name: "raw", Match: Match{Interface: p1.Interface}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{
		DevlinkParams: []Setting{{"cqe_compress_type", "balanced"}}}}
	both, other := nv, raw
	both.Firmware.DevlinkParams = raw.Firmware.DevlinkParams
	other.Name, other.Match = "other", nv.Match
	other.Firmware.DevlinkParams = []Setting{{"cqe_compress_type", "aggressive"}}
	check := func(t *testing.T) {
		t.Helper()
		for want, profiles := range map[string][]Profile{
			"are the same setting of 0000:3b:00; keep one of them": {both},
			"nvConfig.CQE_COMPRESSION (profile nv)":                {nv, raw},
			"belongs to the whole adapter":                         {other, raw},
		} {
			n := newMlx5NIC()
			res, _, err := runReconcile(t, &Config{Profiles: profiles}, []PF{p0, p1}, n.backend())
			if err == nil || !strings.Contains(err.Error(), want) || res.Reboot || len(n.sets) != 0 || n.compress != "balanced" {
				t.Fatalf("%s: %v sets %v", want, err, n.sets)
			}
		}
	}
	t.Run("no lockdown", check)
	lockKernel(t)
	t.Run("lockdown", check)
}

// TestMlx5CQEResume: devlink shows no active value, so after a store in this
// boot only the journal knows that the reboot is missing.
func TestMlx5CQEResume(t *testing.T) {
	lockKernel(t)
	n, j := newMlx5NIC(), &Journal{}
	p0, _ := mlx5Ports()
	p := Profile{Name: "p", Match: Match{VendorID: "15b3"}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{
		NVConfig: []Setting{{"CQE_COMPRESSION", "1"}}}}
	for run := range 2 {
		res, _, err := runReconcileJournal(t, &Config{Profiles: []Profile{p}}, []PF{p0}, j, n.backend())
		if err != nil || !res.Reboot || len(n.sets) != 1 {
			t.Fatalf("run %d: %v reboot %v sets %v", run, err, res.Reboot, n.sets)
		}
	}
	// The next boot has no journal: the stored value is active.
	if res, _, err := runReconcile(t, &Config{Profiles: []Profile{p}}, []PF{p0}, n.backend()); err != nil || res.Reboot {
		t.Fatalf("next boot: %v reboot %v", err, res.Reboot)
	}
}

// TestLockdownBlocksReadableNV: mstconfig can sometimes read under lockdown,
// but not store. Its setting stops the run before devlink stores another one.
func TestLockdownBlocksReadableNV(t *testing.T) {
	lockKernel(t)
	n := newMlx5NIC()
	p0, p1 := mlx5Ports()
	p1.LinkType = "eth"
	cmd := &fakeCmd{out: map[string]string{queryCmd("mstconfig", p1.PCIAddress): "Configurations: Default Current Next Boot\n" +
		"LINK_TYPE_P2 ETH(2) ETH(2) ETH(2)\n"}}
	vfs := Profile{Name: "vfs", Match: Match{Interface: p0.Interface}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{MaxVFs: ptr(64)}}
	link := Profile{Name: "link", Match: Match{Interface: p1.Interface}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{LinkType: "ib"}}
	res, _, err := runReconcile(t, &Config{Profiles: []Profile{vfs, link}}, []PF{p0, p1}, n.backend(), NewMstconfig(cmd))
	if err == nil || !strings.Contains(err.Error(), lockdownCode) || res.Reboot || len(n.sets) != 0 || len(cmd.calls) == 0 {
		t.Fatalf("%v sets %v calls %v", err, n.sets, cmd.calls)
	}
}

// TestRaiseBlockedBeforeFirstWrite: one adapter has devlink, the other only an
// mstconfig that can read. The raise fails before it stores the first limit.
func TestRaiseBlockedBeforeFirstWrite(t *testing.T) {
	lockKernel(t)
	n := newMlx5NIC()
	p0, other := mlx5Ports()
	other.PCIAddress = "0000:5e:00.0"
	cmd := &fakeCmd{out: map[string]string{queryCmd("mstconfig", other.PCIAddress): "Configurations: Default Current Next Boot\n" +
		"SRIOV_EN False(0) True(1) True(1)\nNUM_OF_VFS 0 8 8\n"}}
	changed, err := RaiseMaxVFs(context.Background(), slog.Default(), []FirmwareBackend{n.backend(), NewMstconfig(cmd)}, nil, []PF{p0, other}, 32)
	if !errors.Is(err, ErrFirmwareLockdown) || changed || len(n.sets) != 0 {
		t.Fatalf("%v changed %v sets %v", err, changed, n.sets)
	}
}

// TestRaiseJournalFailure: without the journal a later run could not ask for the
// reboot, so nothing is stored.
func TestRaiseJournalFailure(t *testing.T) {
	lockKernel(t)
	n := newMlx5NIC()
	p0, _ := mlx5Ports()
	changed, err := RaiseMaxVFs(context.Background(), slog.Default(), []FirmwareBackend{n.backend()}, &Journal{Path: t.TempDir()}, []PF{p0}, 32)
	if err == nil || changed || len(n.sets) != 0 {
		t.Fatalf("%v changed %v sets %v", err, changed, n.sets)
	}
}

// TestRaiseResume: a new run in the same boot finds the raised limit stored,
// but not active, and must still ask for the reboot. A limit that was high
// before does not.
func TestRaiseResume(t *testing.T) {
	lockKernel(t)
	path := filepath.Join(t.TempDir(), "journal.json")
	n := newMlx5NIC()
	p0, p1 := mlx5Ports()
	raise := func(limit int) (bool, error) {
		return RaiseMaxVFs(context.Background(), slog.Default(), []FirmwareBackend{n.backend()}, &Journal{Path: path}, []PF{p0, p1}, limit)
	}
	if changed, err := raise(8); err != nil || changed {
		t.Fatalf("stored before: %v %v", changed, err)
	}
	for run := range 2 {
		if changed, err := raise(32); err != nil || !changed {
			t.Fatalf("run %d: %v %v", run, changed, err)
		}
	}
	if want := []string{"0 enable_sriov=true", "0 total_vfs=32"}; len(n.sets) != 6 || !reflect.DeepEqual(n.sets[:2], want) {
		t.Fatalf("sets %v", n.sets)
	}
}

// TestMlx5SiblingReadFails: the driver reports a failed register read as
// EOPNOTSUPP. The other port then has settings that BOOTy would lose, so it
// writes nothing. A function without the parameters is no such port.
func TestMlx5SiblingReadFails(t *testing.T) {
	p0, _ := mlx5Ports()
	for errno, wantErr := range map[unix.Errno]bool{unix.EOPNOTSUPP: true, unix.EINVAL: false, unix.ENODEV: false} {
		n := newMlx5NIC()
		b := n.backend()
		b.get = func(bus, addr, name string) (*netlink.DevlinkParam, error) {
			if addr != p0.PCIAddress {
				return nil, errno
			}
			return n.get(bus, addr, name)
		}
		_, err := b.Apply(context.Background(), &p0, &FirmwareSettings{MaxVFs: ptr(64)})
		if (err != nil) != wantErr || wantErr != (len(n.sets) == 0) {
			t.Errorf("%v: %v sets %v", errno, err, n.sets)
		}
	}
}

// TestLockdownBlocksUnverified: a setting that nobody can read stops the run
// before the first write, too.
func TestLockdownBlocksUnverified(t *testing.T) {
	lockKernel(t)
	n := newMlx5NIC()
	p0, _ := mlx5Ports()
	p := Profile{Name: "p", Match: Match{VendorID: "15b3"}, OnDrift: OnDriftApply, Firmware: FirmwareSettings{MaxVFs: ptr(64),
		DevlinkParams: []Setting{{"enable_sriov", "true"}}}}
	if _, _, err := runReconcile(t, &Config{Profiles: []Profile{p}}, []PF{p0}, n.backend()); err == nil || len(n.sets) != 0 {
		t.Fatalf("%v sets %v", err, n.sets)
	}
}

// TestRestoreOtherPort: the write-back of the other port is tried again, also
// when the first read after the switch fails. When it fails for good, a later
// raise must not report success with SR-IOV off on that port.
func TestRestoreOtherPort(t *testing.T) {
	lockKernel(t)
	p0, p1 := mlx5Ports()
	raise := func(b *DevlinkParams) error {
		_, err := RaiseMaxVFs(context.Background(), slog.Default(), []FirmwareBackend{b}, nil, []PF{p0, p1}, 32)
		return err
	}
	const port1 = "0000:3b:00.1"

	n := newMlx5NIC()
	n.setFails[port1+" enable_sriov"] = 2
	if err := raise(n.backend()); err != nil || n.stored(port1) != (mlx5VFs{true, 32}) {
		t.Errorf("two failed writes: %v stored %+v", err, n.stored(port1))
	}

	n = newMlx5NIC()
	b, failed := n.backend(), false
	b.get = func(bus, addr, name string) (*netlink.DevlinkParam, error) {
		if addr == port1 && n.perPF && !failed {
			failed = true
			return nil, unix.EOPNOTSUPP
		}
		return n.get(bus, addr, name)
	}
	if _, err := b.Apply(context.Background(), &p0, &FirmwareSettings{MaxVFs: ptr(32)}); err != nil || !failed ||
		n.stored(port1) != (mlx5VFs{true, 8}) {
		t.Errorf("one failed read: %v stored %+v", err, n.stored(port1))
	}

	n = newMlx5NIC()
	n.setErr[port1+" enable_sriov"] = unix.EIO
	if err := raise(n.backend()); !errors.Is(err, unix.EIO) {
		t.Errorf("failed for good: %v", err)
	}
	delete(n.setErr, port1+" enable_sriov")
	if err := raise(n.backend()); err == nil || !strings.Contains(err.Error(), "stored as off") {
		t.Errorf("raise with a lost port: %v stored %+v", err, n.stored(port1))
	}
}
