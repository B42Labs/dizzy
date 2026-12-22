package placement

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/B42Labs/dizzy/internal/resource"
)

// namespace is the UUIDv5 namespace of every UUID dizzy chooses in Placement,
// itself UUIDv5(NameSpaceURL, "https://github.com/B42Labs/dizzy"). Changing it
// orphans the resources of every earlier run.
var namespace = uuid.MustParse("4555e51a-f833-5017-8f79-4eb9cce24405")

// The name prefixes of every provider, and of every custom resource class and
// trait, this tool creates. A class or trait name may hold only A-Z, 0-9 and _.
const (
	namePrefix   = "dizzy-"
	customPrefix = "CUSTOM_DIZZY_"
)

var (
	runIDPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)
	providerName = regexp.MustCompile(`^` + namePrefix + `([0-9a-f]{8})-(.+)$`)
	customName   = regexp.MustCompile(`^` + customPrefix + `([0-9A-F]{8})_((?:TR|RC)_[0-9]{4,})$`)
)

// ValidRunID reports whether runID has the form of a dizzy run id, 8 lowercase
// hex characters.
func ValidRunID(runID string) bool { return runIDPattern.MatchString(runID) }

// checkRunID refuses a run id that ValidRunID does not accept, so a listing by
// run can never widen to other runs, or to objects dizzy does not own.
func checkRunID(runID string) error {
	if !ValidRunID(runID) {
		return fmt.Errorf("invalid run id %q: want 8 lowercase hex characters", runID)
	}
	return nil
}

// derive returns the UUID of path, which starts with a run id, in dizzy's
// namespace.
func derive(path string) string { return uuid.NewSHA1(namespace, []byte(path)).String() }

// AggregateID is the UUID of the aggregate every provider of a run joins.
func AggregateID(runID string) string { return derive(runID + "/aggregate") }

// ProviderID is the UUID of a run's provider with the given logical name.
func ProviderID(runID, logical string) string {
	return derive(runID + "/resource_provider/" + logical)
}

// ConsumerID is the UUID of a run's consumer with the given logical name.
func ConsumerID(runID, logical string) string { return derive(runID + "/allocation/" + logical) }

// resourceName is the cloud name of a run's provider.
func resourceName(runID, logical string) string { return namePrefix + runID + "-" + logical }

// customClassOrTrait is the cloud name of a run's resource class or trait.
func customClassOrTrait(runID, logical string) string {
	return customRunPrefix(runID) + strings.ToUpper(strings.ReplaceAll(logical, "-", "_"))
}

// customRunPrefix is the prefix every resource class and trait of a run shares.
func customRunPrefix(runID string) string { return customPrefix + strings.ToUpper(runID) + "_" }

// ownProvider returns the run id and the logical name of a provider dizzy
// created. A provider is dizzy's own only when its name parses and its UUID is
// the one ProviderID derives from the two parts: anyone may name a compute host
// dizzy-..., but Placement gives it another UUID.
func ownProvider(name, id string) (runID, logical string, ok bool) {
	m := providerName.FindStringSubmatch(name)
	if m == nil || id != ProviderID(m[1], m[2]) {
		return "", "", false
	}
	return m[1], m[2], true
}

// ownClassOrTrait returns the run id and the logical name of a resource class or
// trait dizzy created. Neither has a UUID, so the exact form of the name is the
// whole proof.
func ownClassOrTrait(name string) (runID, logical string, ok bool) {
	m := customName.FindStringSubmatch(name)
	if m == nil {
		return "", "", false
	}
	return strings.ToLower(m[1]), strings.ToLower(strings.ReplaceAll(m[2], "_", "-")), true
}

// ownedByName returns the resource classes or traits among names that dizzy
// created, of runID alone unless it is empty.
func ownedByName(kind resource.Kind, names []string, runID string) []resource.Resource {
	var own []resource.Resource
	for _, name := range names {
		if run, logical, ok := ownClassOrTrait(name); ok && (runID == "" || run == runID) {
			own = append(own, resource.Resource{Kind: kind, Logical: logical, Name: name, ID: name})
		}
	}
	return own
}
