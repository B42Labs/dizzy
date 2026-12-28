package designate

import "testing"

func TestValidRunID(t *testing.T) {
	for _, id := range []string{"a1b2c3d4", "00000000"} {
		if !ValidRunID(id) {
			t.Errorf("ValidRunID(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"", "a1b2c3d", "a1b2c3d45", "A1B2C3D4", "a1b2c3dg", "a1b2c3d*", "a1b2c3d4\n"} {
		if ValidRunID(id) {
			t.Errorf("ValidRunID(%q) = true, want false", id)
		}
	}
}

// TestStamp asserts the stamp holds the run and the kind, and that it is read by
// whole words, wherever they stand in a description.
func TestStamp(t *testing.T) {
	if got := stamp(testRun, KindZone); got != zoneStamp {
		t.Errorf("stamp(zone) = %q, want %q", got, zoneStamp)
	}
	if got := stamp(testRun, KindRecordset); got != rsStamp {
		t.Errorf("stamp(recordset) = %q, want %q", got, rsStamp)
	}
	for _, tc := range []struct {
		description, runID string
		want               bool
	}{
		{zoneStamp, testRun, true},
		{zoneStamp, "", true},
		{"kept by ops: dizzy:type=zone  dizzy:run=a1b2c3d4", testRun, true},
		{zoneStamp, "0badcafe", false},
		{"dizzy:run=a1b2c3d4e dizzy:type=zone", testRun, false},
		{"dizzy:run=a1b2c3d4 dizzy:type=zones", testRun, false},
		{"dizzy:run=a1b2c3d4", "", false},
		{rsStamp, testRun, false},
		{"", testRun, false},
		{"", "", false},
	} {
		if got := stamped(tc.description, tc.runID, KindZone); got != tc.want {
			t.Errorf("stamped(%q, %q) = %v, want %v", tc.description, tc.runID, got, tc.want)
		}
	}
}

// TestProjectIDFromAuth asserts the project id is read from a v3 token auth
// result, and that a client without one reports none rather than guessing.
func TestProjectIDFromAuth(t *testing.T) {
	f := newFakeAPI(t, nil)
	if id, ok := ProjectIDFromAuth(f.service(t, projectToken)); id != testProject || !ok {
		t.Errorf("ProjectIDFromAuth() = %q, %v, want %q, true", id, ok, testProject)
	}
	for name, token := range map[string]map[string]any{"no auth result": nil, "domain token": domainToken} {
		if id, ok := ProjectIDFromAuth(f.service(t, token)); id != "" || ok {
			t.Errorf("ProjectIDFromAuth() with %s = %q, %v, want \"\", false", name, id, ok)
		}
	}
}
