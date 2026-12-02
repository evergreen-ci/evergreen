package units

import (
	"testing"
	"time"

	"github.com/google/go-github/v70/github"
	"github.com/stretchr/testify/assert"
)

func TestFailedPRDeliveries(t *testing.T) {
	cutoff := time.Now().Add(-webhookRedeliveryMinAge)
	old := cutoff.Add(-time.Minute)
	delivery := func(id int64, guid, event, action string, statusCode int, redelivery bool, deliveredAt time.Time) *github.HookDelivery {
		return &github.HookDelivery{
			ID:          github.Ptr(id),
			GUID:        github.Ptr(guid),
			Event:       github.Ptr(event),
			Action:      github.Ptr(action),
			StatusCode:  github.Ptr(statusCode),
			Redelivery:  github.Ptr(redelivery),
			DeliveredAt: &github.Timestamp{Time: deliveredAt},
		}
	}

	deliveries := []*github.HookDelivery{
		delivery(1, "failed", "pull_request", "synchronize", 502, false, old),
		delivery(2, "timed_out", "pull_request", "opened", 0, false, old),
		delivery(3, "succeeded", "pull_request", "synchronize", 200, false, old),
		delivery(4, "redelivered", "pull_request", "synchronize", 500, false, old),
		delivery(5, "redelivered", "pull_request", "synchronize", 500, true, cutoff),
		delivery(6, "too_recent", "pull_request", "synchronize", 500, false, cutoff.Add(time.Minute)),
		delivery(7, "closed", "pull_request", "closed", 500, false, old),
		delivery(8, "comment", "issue_comment", "created", 500, false, old),
	}

	var ids []int64
	for _, d := range failedPRDeliveries(deliveries, cutoff) {
		ids = append(ids, d.GetID())
	}
	assert.Equal(t, []int64{1, 2}, ids)
}
