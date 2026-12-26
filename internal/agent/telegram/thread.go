//go:build agent

package telegram

import (
	"errors"
	"strconv"
	"strings"
	"sync"
)

// Telegram has no threads in plain groups, only replies, yet an answer in a
// busy group must be attached to its question, and a person must be able to
// carry on the conversation. So Target.Thread in a group names a question
// chain rather than a Telegram object:
//
//	""            a private chat (or a group answer with nothing to attach to)
//	"42"          forum topic 42, as agentapi documents
//	"42:1001"     topic 42, answers attached to message 1001
//	":1001"       no topic, answers attached to message 1001
//
// The message after the colon is the chain's first question. Every message
// the bot sends with such a Thread is remembered (in memory, bounded), and a
// person replying to one of them gets the same Thread back: the same
// conversation for the session manager, which keys on Reply, and answers
// attached to the same question, much as a Slack thread keeps its root.
// After a restart, or once the memory has moved on, a reply to an old answer
// starts a new chain at the reply.

// formatThread builds a Thread from a forum topic (0 for none) and the
// message answers are attached to (0 for none).
func formatThread(topic, replyTo int64) string {
	t := ""
	if topic != 0 {
		t = strconv.FormatInt(topic, 10)
	}
	if replyTo == 0 {
		return t
	}
	return t + ":" + strconv.FormatInt(replyTo, 10)
}

// parseThread is formatThread's inverse.
func parseThread(s string) (topic, replyTo int64, err error) {
	if s == "" {
		return 0, 0, nil
	}
	ts, rs, chained := strings.Cut(s, ":")
	if ts != "" {
		if topic, err = strconv.ParseInt(ts, 10, 64); err != nil {
			return 0, 0, errors.New("telegram: invalid thread " + strconv.Quote(s))
		}
	}
	if chained {
		if replyTo, err = strconv.ParseInt(rs, 10, 64); err != nil {
			return 0, 0, errors.New("telegram: invalid thread " + strconv.Quote(s))
		}
	}
	return topic, replyTo, nil
}

// msgKey names one message: chat id and message id.
func msgKey(chat string, msg int64) string { return chat + "/" + strconv.FormatInt(msg, 10) }

// boundedMap is a map that forgets its oldest entries past a size, enough
// for the little state the channel keeps about its own recent messages.
type boundedMap[T any] struct {
	mu    sync.Mutex
	max   int
	m     map[string]T
	order []string
}

func newBoundedMap[T any](max int) *boundedMap[T] {
	return &boundedMap[T]{max: max, m: make(map[string]T)}
}

func (b *boundedMap[T]) put(k string, v T) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.m[k]; !ok {
		b.order = append(b.order, k)
	}
	b.m[k] = v
	for len(b.order) > b.max {
		delete(b.m, b.order[0])
		b.order = b.order[1:]
	}
}

func (b *boundedMap[T]) get(k string) (T, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.m[k]
	return v, ok
}
