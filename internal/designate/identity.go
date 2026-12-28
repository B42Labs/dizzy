package designate

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"

	"github.com/B42Labs/dizzy/internal/resource"
)

// namePrefix starts the name of every zone this tool creates.
const namePrefix = "dizzy-"

// Keys of the stamp binding a created resource to a tester run and its kind.
// They mirror the tag keys the other services use.
const (
	metaRun  = "dizzy:run"
	metaType = "dizzy:type"
)

var runIDPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)

// ValidRunID reports whether runID has the form of a dizzy run id, 8 lowercase
// hex characters.
func ValidRunID(runID string) bool { return runIDPattern.MatchString(runID) }

// checkRunID refuses a run id that ValidRunID does not accept, so a listing by
// run can never widen to other runs, or to zones dizzy does not own.
func checkRunID(runID string) error {
	if !ValidRunID(runID) {
		return fmt.Errorf("invalid run id %q: want 8 lowercase hex characters", runID)
	}
	return nil
}

// stamp returns the description a run's object of kind gets. Designate has
// neither tags nor metadata, and a zone's attributes steer its pool scheduler,
// so the description carries the identity.
func stamp(runID string, kind resource.Kind) string {
	return metaRun + "=" + runID + " " + metaType + "=" + string(kind)
}

// stamped reports whether description carries the stamp of an object of kind, of
// runID alone unless it is empty. It compares whole words, so the stamp of run
// a1b2c3d4 is not one of a longer id that starts the same.
func stamped(description, runID string, kind resource.Kind) bool {
	words := strings.Fields(description)
	return slices.Contains(words, metaType+"="+string(kind)) &&
		(runID == "" || slices.Contains(words, metaRun+"="+runID))
}

// ProjectIDFromAuth extracts the authenticated project id from the v3 token auth
// result. It returns false when the result was not recorded (e.g. a manually
// supplied token), is not a v3 create-token result, or names no project (a
// domain-scoped token), so the caller can refuse or skip rather than guess.
func ProjectIDFromAuth(gc *gophercloud.ServiceClient) (string, bool) {
	tr, ok := gc.GetAuthResult().(tokens.CreateResult)
	if !ok {
		return "", false
	}
	project, err := tr.ExtractProject()
	if err != nil || project == nil || project.ID == "" {
		return "", false
	}
	return project.ID, true
}
