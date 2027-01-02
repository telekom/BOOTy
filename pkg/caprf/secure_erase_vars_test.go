package caprf

import (
	"strings"
	"testing"
)

func TestParseVarsDeprovisionSecureErase(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "0": false, "true": true, "1": true, "YES": true} {
		cfg, err := ParseVars(strings.NewReader("DEPROVISION_SECURE_ERASE=" + value + "\n"))
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if cfg.Deprovision.SecureErase != want || cfg.Provision.Disk.SecureErase {
			t.Errorf("DEPROVISION_SECURE_ERASE=%q: deprovision %v, provision %v; want %v, false",
				value, cfg.Deprovision.SecureErase, cfg.Provision.Disk.SecureErase, want)
		}
	}
	// A typo must not turn the requested erase into a wipe.
	if _, err := ParseVars(strings.NewReader("DEPROVISION_SECURE_ERASE=ture\n")); err == nil {
		t.Fatal("a typo in DEPROVISION_SECURE_ERASE was accepted")
	}
	// SECURE_ERASE stays a provisioning option.
	cfg, err := ParseVars(strings.NewReader("SECURE_ERASE=true\n"))
	if err != nil || cfg.Deprovision.SecureErase {
		t.Fatalf("SECURE_ERASE=true: deprovision secure erase %v, %v; want false", cfg.Deprovision.SecureErase, err)
	}
}

// A standby command can ask for the secure erase, but not weaken it.
func TestStandbyPayloadCannotWeakenDeprovisionSecureErase(t *testing.T) {
	const on = "DEPROVISION_SECURE_ERASE=true"
	for _, tc := range []struct {
		base, payload string
		refused       bool
	}{
		{"", on, false},
		{on, "DEPROVISION_SECURE_ERASE=false", true},
		{on, "SECURE_ERASE_FALLBACK=wipe", true},
		{on, "HOSTNAME=w", false},
		{on, "SECURE_ERASE_FALLBACK=fail", false},
		{on + "\nSECURE_ERASE_FALLBACK=wipe", "SECURE_ERASE_FALLBACK=fail", false},
		{on + "\nSECURE_ERASE_FALLBACK=fail", "SECURE_ERASE_FALLBACK=wipe", true},
		{"", "SECURE_ERASE_FALLBACK=wipe", false},
	} {
		cfg, _, err := MergeCommandVars([]byte(commandBaseVars+"\n"+tc.base+"\n"), []byte(tc.payload))
		if (err != nil) != tc.refused || (tc.refused && !strings.Contains(err.Error(), "DEPROVISION_SECURE_ERASE")) {
			t.Errorf("base %q payload %q: err = %v, want refused %v", tc.base, tc.payload, err, tc.refused)
		}
		if err == nil && cfg.Deprovision.SecureErase != (strings.HasPrefix(tc.base, on) || tc.payload == on) {
			t.Errorf("base %q payload %q: secure erase = %v", tc.base, tc.payload, cfg.Deprovision.SecureErase)
		}
	}
	useDeployRoot(t)
	c := &Client{vars: []byte(baseAgentVars + "\n" + on + "\n")}
	cfg, _, err := applyArchive(c, deployArchive(t, archiveEntry{name: "deploy/vars", body: "HOSTNAME=w\nSECURE_ERASE_FALLBACK=wipe\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Deprovision.SecureErase || cfg.Provision.Disk.SecureEraseFallback != "" {
		t.Fatalf("the deploy archive weakened the secure erase: %v, fallback %q", cfg.Deprovision.SecureErase, cfg.Provision.Disk.SecureEraseFallback)
	}
}
