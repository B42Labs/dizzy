package placement

import "testing"

// TestDerivedUUIDs pins the UUIDs of the issue's example run. A change here
// means every resource of an earlier run is orphaned.
func TestDerivedUUIDs(t *testing.T) {
	for _, tc := range []struct{ name, got, want string }{
		{"namespace", namespace.String(), "4555e51a-f833-5017-8f79-4eb9cce24405"},
		{"aggregate", AggregateID(testRun), "694897fe-b930-5dbe-bdcd-6d26e63e0acf"},
		{"provider", ProviderID(testRun, "rp-0001"), "94411d44-44e9-57c3-8889-c224bc5f9578"},
		{"consumer", ConsumerID(testRun, "alloc-0001"), "efda2e6d-8dc9-5983-bbca-ef843f39214c"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s UUID = %s, want %s", tc.name, tc.got, tc.want)
		}
	}
}

func TestCloudNames(t *testing.T) {
	if got, want := resourceName(testRun, "rp-0001"), "dizzy-a1b2c3d4-rp-0001"; got != want {
		t.Errorf("provider name = %s, want %s", got, want)
	}
	for logical, want := range map[string]string{
		"rc-0001": "CUSTOM_DIZZY_A1B2C3D4_RC_0001",
		"tr-0001": "CUSTOM_DIZZY_A1B2C3D4_TR_0001",
	} {
		if got := customClassOrTrait(testRun, logical); got != want {
			t.Errorf("name of %s = %s, want %s", logical, got, want)
		}
	}
}

func TestValidRunID(t *testing.T) {
	for runID, want := range map[string]bool{
		"a1b2c3d4": true, "00000000": true,
		"": false, "A1B2C3D4": false, "xyz": false, "a1b2c3d": false, "a1b2c3d4e": false, "a1b2c3d4\n": false, "a1b2c3g4": false,
	} {
		if got := ValidRunID(runID); got != want {
			t.Errorf("ValidRunID(%q) = %v, want %v", runID, got, want)
		}
	}
}

// TestOwnProvider asserts a provider is dizzy's own only when its name and its
// UUID both say so.
func TestOwnProvider(t *testing.T) {
	own := ProviderID(testRun, "rp-0001")
	for _, tc := range []struct {
		name, provider, id string
		want               bool
	}{
		{"both match", "dizzy-a1b2c3d4-rp-0001", own, true},
		{"foreign UUID", "dizzy-a1b2c3d4-rp-0001", "0b0b0b0b-0000-4000-8000-000000000000", false},
		{"UUID of another provider of the run", "dizzy-a1b2c3d4-rp-0002", own, false},
		{"UUID of another run", "dizzy-ffffffff-rp-0001", own, false},
		{"foreign name", "compute-01", own, false},
		{"run id in upper case", "dizzy-A1B2C3D4-rp-0001", own, false},
		{"no logical name", "dizzy-a1b2c3d4-", ProviderID(testRun, ""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, logical, ok := ownProvider(tc.provider, tc.id)
			if ok != tc.want {
				t.Fatalf("ownProvider(%q, %s) = %v, want %v", tc.provider, tc.id, ok, tc.want)
			}
			if ok && (run != testRun || logical != "rp-0001") {
				t.Errorf("ownProvider() = %q, %q, want %q, rp-0001", run, logical, testRun)
			}
		})
	}
}

func TestOwnClassOrTrait(t *testing.T) {
	for name, want := range map[string]string{
		"CUSTOM_DIZZY_A1B2C3D4_RC_0001":  "rc-0001",
		"CUSTOM_DIZZY_A1B2C3D4_TR_12345": "tr-12345",
		"CUSTOM_DIZZY_A1B2C3D4_TR_001":   "",
		"CUSTOM_DIZZY_a1b2c3d4_TR_0001":  "",
		"CUSTOM_DIZZY_A1B2C3D4_XX_0001":  "",
		"CUSTOM_DIZZY_A1B2C3D4_TR_0001X": "",
		"CUSTOMXDIZZY_A1B2C3D4_TR_0001":  "",
		"VCPU":                           "",
	} {
		run, logical, ok := ownClassOrTrait(name)
		if ok != (want != "") || logical != want || (ok && run != testRun) {
			t.Errorf("ownClassOrTrait(%s) = %q, %q, %v, want logical name %q", name, run, logical, ok, want)
		}
	}
}
