package data

import (
	"context"
	"fmt"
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
	return addGitHubIntent(ctx, intent, projectID, queue, githubIntentMessages{
		kind:          "pull request",
		insertFailed:  "couldn't insert patch intent",
		enqueueFailed: "enqueueing patch intent for processing",
	})
}

func AddGithubMergeIntent(ctx context.Context, intent patch.Intent, projectID string, queue amboy.Queue) error {
	return addGitHubIntent(ctx, intent, projectID, queue, githubIntentMessages{
		kind:          "merge group",
		insertFailed:  "couldn't insert GitHub merge group intent",
		enqueueFailed: "enqueueing GitHub merge group for processing",
	})
}

// githubIntentMessages are the log and error messages for saving one kind of
// GitHub intent.
type githubIntentMessages struct {
	kind          string
	insertFailed  string
	enqueueFailed string
}

func addGitHubIntent(ctx context.Context, intent patch.Intent, projectID string, queue amboy.Queue, msgs githubIntentMessages) error {
	if err := intent.Insert(ctx); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":   msgs.insertFailed,
			"id":        intent.ID(),
			"type":      intent.GetType(),
			"requester": intent.RequesterIdentity(),
		}))
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    msgs.insertFailed,
		}
	}

	job := units.NewGitHubPatchIntentProcessor(evergreen.GetEnvironment(), mgobson.NewObjectId(), intent, projectID)
	if err := queue.Put(contextForQueuedJob(ctx), job); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":    "GitHub hook",
			"message":   fmt.Sprintf("GitHub %s not queued for processing", msgs.kind),
			"intent_id": intent.ID(),
		}))
		// Remove the intent so it doesn't stay unprocessed forever. Otherwise,
		// a redelivery of the same webhook can't save it again and it blocks
		// merge queue patch recovery for its merge group.
		grip.Error(ctx, message.WrapError(patch.RemoveIntent(ctx, intent.ID()), message.Fields{
			"source":    "GitHub hook",
			"message":   fmt.Sprintf("could not remove unqueued GitHub %s intent", msgs.kind),
			"intent_id": intent.ID(),
		}))

		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    msgs.enqueueFailed,
		}
	}

	grip.Info(ctx, message.Fields{
		"message":     fmt.Sprintf("GitHub %s queued", msgs.kind),
		"intent_type": intent.GetType(),
		"intent_id":   intent.ID(),
	})

	return nil
}

func contextForQueuedJob(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}
