package placement

import (
	"strings"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"
)

func versionDocument(lowest, highest string) answer {
	return answer{200, `{"versions":[{"id":"v1.0","min_version":"` + lowest + `","max_version":"` + highest + `","status":"CURRENT","links":[]}]}`}
}

// TestCheckMicroversion asserts a cloud below 1.38 is refused with both
// versions named, and that the probe itself names no microversion while every
// other request names 1.38.
func TestCheckMicroversion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  answer
		wantErr string
	}{
		{"exactly 1.38", versionDocument("1.0", "1.38"), ""},
		{"newer", versionDocument("1.0", "1.39"), ""},
		{"older", versionDocument("1.0", "1.37"), "placement supports microversions 1.0 to 1.37, dizzy placement needs 1.38 (Xena or newer)"},
		{"unreachable", answer{503, ""}, "reading the microversions placement supports: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t, map[string][]answer{"GET /": {tc.answer}, "GET /resource_providers": {{200, `{"resource_providers":[]}`}}})
			gc := f.serviceClient()
			err := CheckMicroversion(t.Context(), gc)
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.HasPrefix(err.Error(), tc.wantErr)) {
				t.Errorf("CheckMicroversion() = %v, want %q", err, tc.wantErr)
			}
			if err := CheckPrivilege(t.Context(), gc); err != nil {
				t.Errorf("CheckPrivilege() = %v, want nil", err)
			}
			if got := []string{f.requests[0].version, f.requests[1].version}; got[0] != "" || got[1] != "placement 1.38" {
				t.Errorf("OpenStack-API-Version headers = %q, want none and placement 1.38", got)
			}
		})
	}
}

// TestCheckPrivilege asserts the probe asks for a name nothing carries, that a
// 403 names the two roles and the override, and that any other failure is
// reported as such.
func TestCheckPrivilege(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"GET /resource_providers": {{200, `{"resource_providers":[]}`}, {403, ""}, {500, ""}}})
	gc := f.serviceClient()
	if err := CheckPrivilege(t.Context(), gc); err != nil {
		t.Errorf("CheckPrivilege() = %v, want nil", err)
	}
	want := "placement denied the provider listing: dizzy placement needs the 'admin' role, or 'service' where the cloud's policy grants it (use --privilege admin to override)"
	if err := CheckPrivilege(t.Context(), gc); err == nil || err.Error() != want {
		t.Errorf("CheckPrivilege() = %v, want %q", err, want)
	}
	if err := CheckPrivilege(t.Context(), gc); err == nil || !strings.HasPrefix(err.Error(), "checking placement privileges: ") {
		t.Errorf("CheckPrivilege() = %v, want a wrapped 500", err)
	}
	if got := f.lines()[0]; got != "GET /resource_providers?name=dizzy-precheck" {
		t.Errorf("probe = %s, want the dizzy-precheck filter", got)
	}
}

// createResult and getResult are the two token results a provider client can
// hold: of a token it requested, and of a pre-issued one it looked up.
func createResult(token map[string]any) gophercloud.AuthResult {
	var r tokens.CreateResult
	r.Body = map[string]any{"token": token}
	return r
}

func getResult(token map[string]any) gophercloud.AuthResult {
	var r tokens.GetResult
	r.Body = map[string]any{"token": token}
	return r
}

// TestIdentityFromAuth asserts both ids are read from either kind of token
// result, and that a token without one of them is refused.
func TestIdentityFromAuth(t *testing.T) {
	project, user := map[string]any{"id": "pid"}, map[string]any{"id": "uid"}
	for _, tc := range []struct {
		name string
		auth gophercloud.AuthResult
		ok   bool
	}{
		{"requested token", createResult(map[string]any{"project": project, "user": user}), true},
		{"pre-issued token", getResult(map[string]any{"project": project, "user": user}), true},
		{"no project", createResult(map[string]any{"user": user}), false},
		{"no user", createResult(map[string]any{"project": project}), false},
		{"pre-issued token without a project", getResult(map[string]any{"user": user}), false},
		{"no token result", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pc := &gophercloud.ProviderClient{}
			if tc.auth != nil {
				if err := pc.SetTokenAndAuthResult(tc.auth); err != nil {
					t.Fatal(err)
				}
			}
			projectID, userID, err := IdentityFromAuth(&gophercloud.ServiceClient{ProviderClient: pc})
			if tc.ok {
				if projectID != "pid" || userID != "uid" || err != nil {
					t.Errorf("IdentityFromAuth() = %q, %q, %v, want pid, uid, nil", projectID, userID, err)
				}
				return
			}
			if err == nil || err.Error() != "placement claims need the project and user id of the token" {
				t.Errorf("IdentityFromAuth() = %v, want the missing identity error", err)
			}
		})
	}
}
