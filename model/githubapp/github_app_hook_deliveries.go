package githubapp

import (
	"context"
	"time"

	"github.com/google/go-github/v70/github"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

// ListHookDeliveries returns the app's webhook deliveries from newest to
// oldest, stopping at the first one delivered before since or once maxPages
// pages have been read.
func (g *GithubAppAuth) ListHookDeliveries(ctx context.Context, since time.Time, maxPages int) ([]*github.HookDelivery, error) {
	client, err := getGitHubClientForAuth(g, retryConfig{})
	if err != nil {
		return nil, errors.Wrap(err, "getting GitHub app client")
	}
	defer client.Close()

	var deliveries []*github.HookDelivery
	opts := &github.ListCursorOptions{PerPage: 100}
	for range maxPages {
		page, resp, err := client.Apps.ListHookDeliveries(ctx, opts)
		if resp != nil {
			resp.Body.Close()
		}
		if err != nil {
			return nil, errors.Wrap(err, "listing app webhook deliveries")
		}
		for _, d := range page {
			if d.GetDeliveredAt().Before(since) {
				return deliveries, nil
			}
			deliveries = append(deliveries, d)
		}
		if resp.Cursor == "" {
			return deliveries, nil
		}
		opts.Cursor = resp.Cursor
	}
	grip.Warning(ctx, message.Fields{
		"message":    "stopped listing app webhook deliveries at the page limit before reaching the lookback",
		"max_pages":  maxPages,
		"since":      since,
		"deliveries": len(deliveries),
	})
	return deliveries, nil
}

// GetHookDelivery returns the app's webhook delivery, including its request
// payload.
func (g *GithubAppAuth) GetHookDelivery(ctx context.Context, deliveryID int64) (*github.HookDelivery, error) {
	client, err := getGitHubClientForAuth(g, retryConfig{})
	if err != nil {
		return nil, errors.Wrap(err, "getting GitHub app client")
	}
	defer client.Close()

	delivery, resp, err := client.Apps.GetHookDelivery(ctx, deliveryID)
	if resp != nil {
		resp.Body.Close()
	}
	return delivery, errors.Wrapf(err, "getting app webhook delivery %d", deliveryID)
}

// RedeliverHookDelivery asks GitHub to send the app's webhook delivery again.
func (g *GithubAppAuth) RedeliverHookDelivery(ctx context.Context, deliveryID int64) error {
	client, err := getGitHubClientForAuth(g, retryConfig{})
	if err != nil {
		return errors.Wrap(err, "getting GitHub app client")
	}
	defer client.Close()

	_, resp, err := client.Apps.RedeliverHookDelivery(ctx, deliveryID)
	if resp != nil {
		resp.Body.Close()
	}
	// GitHub accepts redeliveries asynchronously.
	var accepted *github.AcceptedError
	if errors.As(err, &accepted) {
		return nil
	}
	return errors.Wrapf(err, "redelivering app webhook delivery %d", deliveryID)
}
