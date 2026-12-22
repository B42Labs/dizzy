package placement

import (
	"context"
	"errors"
	"fmt"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"
	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceproviders"
	"github.com/gophercloud/gophercloud/v2/openstack/utils"
)

// CheckMicroversion refuses a cloud whose Placement does not support the
// microversion gc is pinned to. The probe names no microversion itself, so it
// works on a cloud that is too old. It reads only and is not timed.
func CheckMicroversion(ctx context.Context, gc *gophercloud.ServiceClient) error {
	supported, err := utils.GetSupportedMicroversions(ctx, gc)
	if err != nil {
		return fmt.Errorf("reading the microversions placement supports: %w", err)
	}
	ok, err := supported.IsSupported(gc.Microversion)
	if err != nil {
		return fmt.Errorf("checking the placement microversion: %w", err)
	}
	if !ok {
		return fmt.Errorf("placement supports microversions %d.%d to %d.%d, dizzy placement needs %s (Xena or newer)",
			supported.MinMajor, supported.MinMinor, supported.MaxMajor, supported.MaxMinor, gc.Microversion)
	}
	return nil
}

// CheckPrivilege refuses a token that may not list providers, the narrowest
// read every other call depends on. It asks for a name nothing carries, so the
// answer is empty. It reads only and is not timed.
func CheckPrivilege(ctx context.Context, gc *gophercloud.ServiceClient) error {
	_, err := resourceproviders.List(gc, resourceproviders.ListOpts{Name: "dizzy-precheck"}).AllPages(ctx)
	if IsForbidden(err) {
		return errors.New("placement denied the provider listing: dizzy placement needs the 'admin' role, or 'service' where the cloud's policy grants it (use --privilege admin to override)")
	}
	if err != nil {
		return fmt.Errorf("checking placement privileges: %w", err)
	}
	return nil
}

// IdentityFromAuth returns the project and the user of the client's token,
// which Placement records with every claim. It fails when the token names
// either not at all, as an unscoped one does. A pre-issued token is read like
// one the client requested itself.
func IdentityFromAuth(gc *gophercloud.ServiceClient) (projectID, userID string, err error) {
	var scope interface {
		ExtractProject() (*tokens.Project, error)
		ExtractUser() (*tokens.User, error)
	}
	switch ar := gc.GetAuthResult().(type) {
	case tokens.CreateResult:
		scope = ar
	case tokens.GetResult:
		scope = ar
	default:
		return "", "", errNoIdentity
	}
	project, err := scope.ExtractProject()
	if err != nil {
		return "", "", fmt.Errorf("reading the project of the token: %w", err)
	}
	user, err := scope.ExtractUser()
	if err != nil {
		return "", "", fmt.Errorf("reading the user of the token: %w", err)
	}
	if project == nil || project.ID == "" || user == nil || user.ID == "" {
		return "", "", errNoIdentity
	}
	return project.ID, user.ID, nil
}

// errNoIdentity is IdentityFromAuth's refusal of a token without a project or a
// user.
var errNoIdentity = errors.New("placement claims need the project and user id of the token")
