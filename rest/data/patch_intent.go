package data

import (
	"context"
	"net/http"

	"github.com/evergreen-ci/evergreen"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/units"
	"github.com/evergreen-ci/gimlet"
	"github.com/mongodb/amboy"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
)

// AddGitHubIntent inserts a GitHub PR or merge group intent and queues it to
// be processed into a patch.
func AddGitHubIntent(ctx context.Context, intent patch.Intent, projectID string, queue amboy.Queue) error {
	if err := intent.Insert(ctx); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":   "couldn't insert GitHub intent",
			"id":        intent.ID(),
			"type":      intent.GetType(),
			"requester": intent.RequesterIdentity(),
		}))
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    "couldn't insert GitHub intent",
		}
	}

	job := units.NewGitHubPatchIntentProcessor(evergreen.GetEnvironment(), mgobson.NewObjectId(), intent, projectID)
	if err := queue.Put(contextForQueuedJob(ctx), job); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":      "GitHub hook",
			"message":     "GitHub intent not queued for processing",
			"intent_type": intent.GetType(),
			"intent_id":   intent.ID(),
		}))
		// Remove the intent so it doesn't stay unprocessed forever. Otherwise,
		// a redelivery of the same webhook can't save it again and it blocks
		// merge queue patch recovery for its merge group.
		grip.Error(ctx, message.WrapError(patch.RemoveIntent(ctx, intent.ID()), message.Fields{
			"source":      "GitHub hook",
			"message":     "could not remove unqueued GitHub intent",
			"intent_type": intent.GetType(),
			"intent_id":   intent.ID(),
		}))

		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    "enqueueing GitHub intent for processing",
		}
	}

	grip.Info(ctx, message.Fields{
		"message":     "GitHub intent queued",
		"intent_type": intent.GetType(),
		"intent_id":   intent.ID(),
	})

	return nil
}

func contextForQueuedJob(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}
