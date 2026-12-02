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

// AddPRPatchIntent inserts the intent and adds it to the queue if PR testing is enabled for the branch.
func AddPRPatchIntent(ctx context.Context, intent patch.Intent, projectID string, queue amboy.Queue) error {
	if err := intent.Insert(ctx); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":   "couldn't insert patch intent",
			"id":        intent.ID(),
			"type":      intent.GetType(),
			"requester": intent.RequesterIdentity(),
		}))
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    "couldn't insert patch intent",
		}
	}

	job := units.NewGitHubPatchIntentProcessor(evergreen.GetEnvironment(), mgobson.NewObjectId(), intent, projectID)
	if err := queue.Put(contextForQueuedJob(ctx), job); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":    "GitHub hook",
			"message":   "GitHub pull request not queued for processing",
			"intent_id": intent.ID(),
		}))
		// Remove the intent so a redelivery of the same webhook can save it
		// again.
		grip.Error(ctx, message.WrapError(patch.RemoveIntent(ctx, intent.ID()), message.Fields{
			"source":    "GitHub hook",
			"message":   "could not remove unqueued GitHub pull request intent",
			"intent_id": intent.ID(),
		}))

		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    "enqueueing patch intent for processing",
		}
	}

	grip.Info(ctx, message.Fields{
		"message":     "GitHub pull request queued",
		"intent_type": intent.GetType(),
		"intent_id":   intent.ID(),
	})

	return nil
}

func AddGithubMergeIntent(ctx context.Context, intent patch.Intent, projectID string, queue amboy.Queue) error {
	if err := intent.Insert(ctx); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":   "couldn't insert GitHub merge group intent",
			"id":        intent.ID(),
			"type":      intent.GetType(),
			"requester": intent.RequesterIdentity(),
		}))
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    "couldn't insert GitHub merge group intent",
		}
	}

	job := units.NewGitHubPatchIntentProcessor(evergreen.GetEnvironment(), mgobson.NewObjectId(), intent, projectID)
	if err := queue.Put(contextForQueuedJob(ctx), job); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":    "GitHub hook",
			"message":   "GitHub merge group not queued for processing",
			"intent_id": intent.ID(),
		}))
		// Remove the intent so it doesn't stay unprocessed forever and block
		// merge queue patch recovery for this merge group.
		grip.Error(ctx, message.WrapError(patch.RemoveIntent(ctx, intent.ID()), message.Fields{
			"source":    "GitHub hook",
			"message":   "could not remove unqueued GitHub merge group intent",
			"intent_id": intent.ID(),
		}))

		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    "enqueueing GitHub merge group for processing",
		}
	}

	grip.Info(ctx, message.Fields{
		"message":     "GitHub merge group queued",
		"intent_type": intent.GetType(),
		"intent_id":   intent.ID(),
	})

	return nil
}

func contextForQueuedJob(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}
