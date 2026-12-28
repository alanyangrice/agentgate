package redisstore

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/alanyangrice/agentgate/internal/admission"
)

// deadLettersKey is a Redis Stream: an append-only log, which is what a
// record of failures wants to be. To read it:
//
//	redis-cli XRANGE gateway:dead_letters - +
const deadLettersKey = "gateway:dead_letters"

// deadLettersKept is about how many dead letters the stream keeps. Older
// ones are dropped, so a server that fails for a whole night cannot fill
// Redis.
const deadLettersKept = 10000

// DeadLetters is an admission.DeadLetters that appends each one to a Redis
// Stream. It also writes each one to the log, so there is still a record
// when Redis is the thing that is down.
type DeadLetters struct {
	Redis redis.Cmdable
	Log   *slog.Logger
}

// Add implements admission.DeadLetters.
func (d DeadLetters) Add(ctx context.Context, dl admission.DeadLetter) error {
	_ = admission.LoggedDeadLetters{Log: d.Log}.Add(ctx, dl)
	err := d.Redis.XAdd(ctx, &redis.XAddArgs{
		Stream: deadLettersKey,
		MaxLen: deadLettersKept,
		Approx: true, // trimming to "about" the limit is much cheaper for Redis
		Values: map[string]any{
			// Plain strings: the Redis client cannot send a named type.
			"request_id":    string(dl.Request.ID),
			"source":        string(dl.Request.Source.Name),
			"priority":      dl.Request.Source.Priority.String(),
			"model":         dl.Request.Model,
			"attempts":      dl.Request.Attempt,
			"prompt_tokens": dl.Request.PromptTokens,
			"reason":        dl.Reason,
			"failed_at":     dl.FailedAt.UTC().Format(time.RFC3339Nano),
		},
	}).Err()
	if err != nil {
		return fmt.Errorf("redis dead letters: %w", err)
	}
	return nil
}
