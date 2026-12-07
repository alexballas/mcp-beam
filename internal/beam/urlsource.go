package beam

import (
	"context"
	"errors"
	"io"
	"sync"
)

// prepareRetainedURLMedia gives an HTTP body its own playback lifetime. Fetching
// follows the preparation context; successful acquisition detaches from that
// context so completing preparation does not abort the receiver's stream.
func (m *Manager) prepareRetainedURLMedia(ctx context.Context, sourceURL string) (string, io.Closer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	attempts, baseBackoff, maxBackoff := m.retrySettings()
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		if m.torrentContext != nil && m.torrentContext.Err() != nil {
			return "", nil, m.torrentContext.Err()
		}
		sourceCtx, cancelSource := context.WithCancel(context.WithoutCancel(ctx))
		retained := &urlSourceCloser{cancel: cancelSource}
		if m.torrentContext != nil {
			retained.stopShutdown = context.AfterFunc(m.torrentContext, cancelSource)
		}
		stopRequest := context.AfterFunc(ctx, cancelSource)
		// This call already accepts cancellation. Run it synchronously so no
		// worker can deliver a body after error cleanup has finished.
		media, mediaType, err := m.prepareURLMedia(sourceCtx, sourceURL)
		retained.body = asCloser(media)
		stopped := stopRequest()
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if sourceCtx.Err() != nil {
			err = sourceCtx.Err()
		} else if !stopped {
			// The preparation watcher has already started cancellation. Such a
			// body cannot be handed to a live playback session.
			err = context.Canceled
		}
		if err == nil {
			return mediaType, retained, nil
		}
		_ = retained.Close()
		lastErr = err
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || attempt >= attempts || !isTransientNetworkError(err) {
			return "", nil, err
		}
		if err := waitForBackoff(ctx, backoffForAttempt(baseBackoff, maxBackoff, attempt)); err != nil {
			return "", nil, err
		}
	}
	return "", nil, lastErr
}

type urlSourceCloser struct {
	cancel       context.CancelFunc
	body         io.Closer
	stopShutdown func() bool
	once         sync.Once
	err          error
}

func (c *urlSourceCloser) Close() error {
	c.once.Do(func() {
		if c.stopShutdown != nil {
			c.stopShutdown()
		}
		c.cancel()
		if c.body != nil {
			c.err = c.body.Close()
		}
	})
	return c.err
}
