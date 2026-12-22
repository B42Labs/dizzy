package mix

import (
	"slices"
	"testing"
)

func TestCheckServices(t *testing.T) {
	for name, names := range map[string][]string{"nil": nil, "empty": {}, "octavia": {"octavia"}, "both": {"octavia", "barbican"}} {
		t.Run(name, func(t *testing.T) {
			if err := CheckServices(names); err != nil {
				t.Errorf("CheckServices(%v) = %v, want nil", names, err)
			}
		})
	}

	t.Run("unsupported", func(t *testing.T) {
		for _, tc := range []struct {
			names []string
			want  string
		}{
			{[]string{"designate"}, `opt-in service "designate" is not supported by this build of dizzy (supported: barbican, octavia)`},
			{[]string{"octavia", "nope"}, `opt-in service "nope" is not supported by this build of dizzy (supported: barbican, octavia)`},
		} {
			if err := CheckServices(tc.names); err == nil || err.Error() != tc.want {
				t.Errorf("CheckServices(%v) = %v, want %q", tc.names, err, tc.want)
			}
		}
	})
}

// TestSupportedServicesReturnsNewSlice confirms SupportedServices lists barbican
// and octavia and hands out a new slice on every call, so a caller that changes it cannot
// change what CheckServices accepts.
func TestSupportedServicesReturnsNewSlice(t *testing.T) {
	got := SupportedServices()
	if want := []string{"barbican", "octavia"}; !slices.Equal(got, want) {
		t.Fatalf("SupportedServices() = %v, want %v", got, want)
	}
	got[0] = "designate"
	if again := SupportedServices(); again[0] != "barbican" {
		t.Errorf("SupportedServices() after changing an earlier result = %v, want [barbican octavia]", again)
	}
	if err := CheckServices([]string{"barbican"}); err != nil {
		t.Errorf("CheckServices([barbican]) after changing an earlier result = %v, want nil", err)
	}
}
