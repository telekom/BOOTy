//go:build linux

package sriov

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Generic devlink parameters for SR-IOV in the NIC. bnxt_en stores
// enable_sriov in the NVM; mlx5_core has both since Linux 6.18.
const (
	paramEnableSRIOV = "enable_sriov"
	paramTotalVFs    = "total_vfs"
)

// nvDevlinkParams are the NVIDIA NV parameters that mlx5_core also offers as
// a permanent devlink parameter. values are the devlink spellings of the NV
// values 0, 1, ...; labels are the ones of mstconfig.
var nvDevlinkParams = map[string]struct {
	param          string
	values, labels []string
}{
	"CQE_COMPRESSION": {"cqe_compress_type", []string{"balanced", "aggressive"}, []string{"BALANCED", "AGGRESSIVE"}},
}

// DevlinkParams is the firmware backend of the devlink parameters that the
// NIC stores (configuration mode permanent): the generic enable_sriov and
// total_vfs, the ones of nvDevlinkParams, and any driver parameter of
// firmware.devlinkParams. It asks the device what it has, so it needs no
// list of kernel versions.
type DevlinkParams struct {
	get func(bus, device, name string) (*netlink.DevlinkParam, error)
	set func(bus, device, name string, cmode uint8, value any) error
}

// NewDevlinkParams returns the backend for the running kernel.
func NewDevlinkParams() *DevlinkParams {
	return &DevlinkParams{get: netlink.DevlinkGetDeviceParamByName, set: netlink.DevlinkSetDeviceParam}
}

// Name implements FirmwareBackend.
func (d *DevlinkParams) Name() string { return "devlink" }

// Tool implements FirmwareBackend.
func (d *DevlinkParams) Tool() string { return ToolsKernel }

// Supports implements FirmwareBackend: every port with a devlink instance.
func (d *DevlinkParams) Supports(pf *PF) bool { return pf.Devlink != nil }

// Read implements FirmwareBackend.
func (d *DevlinkParams) Read(_ context.Context, pf *PF, want *FirmwareSettings) (*FirmwareRead, error) {
	r := &FirmwareRead{}
	unsupported := func(setting, reason string) {
		r.Unsupported = append(r.Unsupported, Unsupported{setting, reason})
	}
	if want.SRIOVEnabled != nil {
		if v, reason := d.permanent(pf, paramEnableSRIOV); reason != "" {
			unsupported(SettingSRIOVEnabled, reason)
		} else {
			r.Values.SRIOVEnabled = boolPtr(v)
		}
	}
	if want.MaxVFs != nil {
		if v, reason := d.permanent(pf, paramTotalVFs); reason != "" {
			unsupported(SettingMaxVFs, reason)
		} else {
			r.Values.MaxVFs = intPtr(v)
		}
	}
	if want.LinkType != "" {
		unsupported(SettingLinkType, "no generic devlink parameter for the link type")
	}
	if want.FWLLDPAgent != nil {
		unsupported(SettingFWLLDPAgent, "a private flag, not a devlink parameter")
	}
	for _, s := range want.NVConfig {
		if v, reason := d.nvPermanent(pf, s); reason != "" {
			unsupported(settingNVPrefix+s.Name, reason)
		} else {
			r.Values.NVConfig = append(r.Values.NVConfig, Setting{s.Name, v})
		}
	}
	for _, s := range want.DevlinkParams {
		if pf.Driver == driverMlx5 && (s.Name == paramEnableSRIOV || s.Name == paramTotalVFs) {
			// A plain write would change the other ports too, see applyVFs.
			unsupported(settingParamPrefix+s.Name, "use sriovEnabled and maxVFs for "+s.Name+" of mlx5")
			continue
		}
		if nv := nvAlias(pf, want.NVConfig, s.Name); nv != "" {
			unsupported(settingParamPrefix+s.Name, "the same setting as nvConfig "+nv+", which the profile sets too; keep one of them")
			continue
		}
		if v, reason := d.permanent(pf, s.Name); reason != "" {
			unsupported(settingParamPrefix+s.Name, reason)
		} else {
			r.Values.DevlinkParams = append(r.Values.DevlinkParams, Setting{s.Name, paramSpell(s.Value, v)})
		}
	}
	return r, nil
}

// nvAlias returns the NV parameter of the profile that is the same setting as
// the devlink parameter, "" when there is none.
func nvAlias(pf *PF, nvConfig []Setting, param string) string {
	for _, s := range nvConfig {
		if pf.Driver == driverMlx5 && nvDevlinkParams[s.Name].param == param {
			return s.Name
		}
	}
	return ""
}

// nvPermanent returns the stored value of an NV parameter that has a devlink
// parameter, in the spelling of the wanted value, or why there is none.
func (d *DevlinkParams) nvPermanent(pf *PF, want Setting) (value, reason string) {
	p, ok := nvDevlinkParams[want.Name]
	if !ok || pf.Driver != driverMlx5 {
		return "", "NVIDIA NV config without a devlink parameter"
	}
	v, reason := d.permanent(pf, p.param)
	if reason != "" {
		return "", reason
	}
	i := slices.Index(p.values, v)
	if i < 0 {
		return "", fmt.Sprintf("devlink parameter %s has the unknown value %q", p.param, v)
	}
	return nvSpell(want.Value, fmt.Sprintf("%s(%d)", p.labels[i], i)), ""
}

// permanent returns the value of a parameter in the permanent mode, or why
// there is none.
func (d *DevlinkParams) permanent(pf *PF, name string) (value, reason string) {
	p, err := d.get(pf.Bus, pf.PCIAddress, name)
	if err != nil {
		if paramMissing(err) {
			return "", fmt.Sprintf("driver %s has no devlink parameter %s", pf.Driver, name)
		}
		return "", fmt.Sprintf("devlink param %s: %v", name, err)
	}
	if v, ok := permanentValue(p); ok {
		return v, ""
	}
	cmodes := make([]string, 0, len(p.Values))
	for _, v := range p.Values {
		cmodes = append(cmodes, cmodeName(v.CMODE))
	}
	return "", fmt.Sprintf("devlink parameter %s is not stored in the NIC (modes %v)", name, cmodes)
}

func permanentValue(p *netlink.DevlinkParam) (string, bool) {
	for _, v := range p.Values {
		if v.CMODE == nl.DEVLINK_PARAM_CMODE_PERMANENT {
			return paramString(v.Data), true
		}
	}
	return "", false
}

// paramMissing reports the errors of a parameter that the device does not
// have: EINVAL for a name the driver did not register, EOPNOTSUPP when the
// NIC firmware refuses the query, ENODEV without a devlink instance.
func paramMissing(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) ||
		errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENODEV)
}

func cmodeName(c uint8) string {
	switch c {
	case nl.DEVLINK_PARAM_CMODE_RUNTIME:
		return "runtime"
	case nl.DEVLINK_PARAM_CMODE_DRIVERINIT:
		return "driverinit"
	}
	return "cmode-" + strconv.Itoa(int(c))
}

func paramString(data any) string {
	switch v := data.(type) {
	case bool:
		return strconv.FormatBool(v)
	case uint8:
		return strconv.FormatUint(uint64(v), 10)
	case uint16:
		return strconv.FormatUint(uint64(v), 10)
	case uint32:
		return strconv.FormatUint(uint64(v), 10)
	case string:
		return v
	}
	return fmt.Sprint(data)
}

// paramSpell returns the wanted spelling of an equal boolean (1, true), so
// the drift check compares equal values as equal.
func paramSpell(want, got string) string {
	w, errW := strconv.ParseBool(want)
	g, errG := strconv.ParseBool(got)
	if errW == nil && errG == nil && w == g {
		return want
	}
	return got
}

// Apply implements FirmwareBackend. Permanent parameters take effect after
// a reboot or a devlink reload. After an error reboot is true when some values
// can be stored already.
func (d *DevlinkParams) Apply(_ context.Context, pf *PF, change *FirmwareSettings) (bool, error) {
	params := slices.Clone(change.DevlinkParams)
	for _, s := range change.NVConfig {
		p := nvDevlinkParams[s.Name]
		i := slices.IndexFunc(p.labels, func(l string) bool { return strings.EqualFold(l, s.Value) })
		if n, err := strconv.Atoi(s.Value); err == nil {
			i = n
		}
		if i < 0 || i >= len(p.values) {
			return false, fmt.Errorf("NV parameter %s: devlink parameter %q takes %v, not %q", s.Name, p.param, p.labels, s.Value)
		}
		params = append(params, Setting{p.param, p.values[i]})
	}
	changed := false
	if change.SRIOVEnabled != nil || change.MaxVFs != nil {
		if err := d.applyVFs(pf, change); err != nil {
			return true, err
		}
		changed = true
	}
	for _, s := range params {
		if err := d.store(pf.Bus, pf.PCIAddress, s.Name, s.Value); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// store writes one parameter in the permanent mode.
func (d *DevlinkParams) store(bus, device, name, value string) error {
	p, err := d.get(bus, device, name)
	if err != nil {
		return fmt.Errorf("devlink param %s: %w", name, err)
	}
	v, err := paramValue(p.Type, value)
	if err != nil {
		return fmt.Errorf("devlink param %s: %w", name, err)
	}
	if err := d.set(bus, device, name, nl.DEVLINK_PARAM_CMODE_PERMANENT, v); err != nil {
		return fmt.Errorf("set devlink param %s=%s: %w", name, value, err)
	}
	return nil
}

// paramValue converts a value to the Go type that netlink sends for the
// parameter type.
func paramValue(typ uint8, s string) (any, error) {
	var bits int
	switch typ {
	case nl.DEVLINK_PARAM_TYPE_BOOL:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return nil, fmt.Errorf("value %q is not a boolean: %w", s, err)
		}
		return b, nil
	case nl.DEVLINK_PARAM_TYPE_STRING:
		return s, nil
	case nl.DEVLINK_PARAM_TYPE_U8:
		bits = 8
	case nl.DEVLINK_PARAM_TYPE_U16:
		bits = 16
	case nl.DEVLINK_PARAM_TYPE_U32:
		bits = 32
	default:
		return nil, fmt.Errorf("parameter type %d is not supported", typ)
	}
	n, err := strconv.ParseUint(s, 10, bits)
	if err != nil {
		return nil, fmt.Errorf("value %q is not a %d-bit number: %w", s, bits, err)
	}
	switch bits {
	case 8:
		return uint8(n), nil
	case 16:
		return uint16(n), nil
	}
	return uint32(n), nil
}
