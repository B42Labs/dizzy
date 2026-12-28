package designate

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/B42Labs/dizzy/internal/resource"
)

// addPending records that a create of kind named name lost its answer and a
// lookup did not find its object, so the next create of that name looks for it
// before it posts again.
func (c *Client) addPending(kind resource.Kind, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending[string(kind)+"/"+name] = struct{}{}
}

// takePending reports whether a create of kind named name is pending and deletes
// the entry, so the name is looked up at most once more unless the caller puts
// it back with addPending.
func (c *Client) takePending(kind resource.Kind, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := string(kind) + "/" + name
	_, ok := c.pending[key]
	delete(c.pending, key)
	return ok
}

// createAdopting creates r, which has everything but its ID, and returns it with
// the ID that lookup or create returned. Designate refuses a second object of
// one name with 409, so a create whose answer was lost is adopted rather than
// posted again. lookup returns the ID of the object an earlier create of r left,
// or "" when there is none.
//
//  1. When an earlier create of the name is pending, lookup runs first. A lookup
//     error puts the name back pending and fails without posting; a 5xx from the
//     list stays retryable. A match is adopted.
//  2. Otherwise create posts the object.
//  3. When the post fails in a way that may have landed (see mayHaveLanded), or
//     with a 409, which says that an earlier one did, lookup runs once while ctx
//     still allows, and a match is adopted. Without a match the name goes pending
//     for the next create, except after a 409: the next create answers 409 again
//     and looks the name up by itself.
//
// Every lookup is timed under <kind>/list and every post under <kind>/create. A
// failed post returns the post's error, not the lookup's, wrapped by wrapWrite.
func (c *Client) createAdopting(ctx context.Context, r resource.Resource, lookup, create func(context.Context) (id string, err error)) (resource.Resource, error) {
	run := func(ctx context.Context, op string, fn func(context.Context) (string, error)) (id string, err error) {
		err = c.timed(ctx, r.Kind, op, func(ctx context.Context) error {
			var fnErr error
			id, fnErr = fn(ctx)
			return fnErr
		})
		return id, err
	}
	adopt := func(id string) resource.Resource {
		r.ID = id
		slog.Info("adopted a designate resource whose create answer was lost", "kind", r.Kind, "name", r.Name, "id", id)
		return r
	}

	if c.takePending(r.Kind, r.Name) {
		id, err := run(ctx, "list", lookup)
		if err != nil {
			c.addPending(r.Kind, r.Name)
			return resource.Resource{}, wrapWrite("creating", r.Kind, r.Logical,
				fmt.Errorf("looking up an earlier create whose answer was lost: %w", err))
		}
		if id != "" {
			return adopt(id), nil
		}
	}

	id, err := run(ctx, "create", create)
	if err == nil {
		r.ID = id
		return r, nil
	}

	attrs := []any{"kind", r.Kind, "name", r.Name, "error", err}
	landed := mayHaveLanded(err)
	if (landed || httpStatus(err) == http.StatusConflict) && ctx.Err() == nil {
		id, lookupErr := run(ctx, "list", lookup)
		if lookupErr == nil && id != "" {
			return adopt(id), nil
		}
		if lookupErr != nil {
			attrs = append(attrs, "lookup", lookupErr)
		}
	}
	if landed {
		c.addPending(r.Kind, r.Name)
		slog.Warn("create failed; a designate resource with this name may be orphaned in the cloud", attrs...)
	} else {
		slog.Warn("create failed", attrs...)
	}
	return resource.Resource{}, wrapWrite("creating", r.Kind, r.Logical, err)
}
