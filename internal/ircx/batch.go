package ircx

import (
	"strings"

	"gopkg.in/irc.v4"
)

// Batch is a complete inbound batch: the BATCH + line that opened it and
// every message tagged with its reference, in order. A nested batch is
// handled when it ends, and whatever it produces is added to its parent.
type Batch struct {
	Ref    string
	Type   string
	Params []string

	// Prefix and Tags come from the BATCH + line.
	Prefix *irc.Prefix
	Tags   irc.Tags

	Messages []*irc.Message
}

// batchFunc turns a complete batch into the messages to deliver in its
// place.
type batchFunc func(*Batch) []*irc.Message

// batcher holds messages until the batch they belong to ends. It's only
// used from the read loop.
type batcher struct {
	open     map[string]*openBatch
	handlers map[string]batchFunc
}

type openBatch struct {
	*Batch
	parent string
}

func newBatcher() batcher {
	return batcher{
		open:     make(map[string]*openBatch),
		handlers: make(map[string]batchFunc),
	}
}

// handle returns the messages to deliver now: m itself, nothing if m is
// held in an open batch, or a finished batch's contents.
func (b *batcher) handle(m *irc.Message) []*irc.Message {
	parent := m.Tags["batch"]

	if m.Command == "BATCH" && len(m.Params) > 0 {
		ref := m.Params[0]

		if ref, ok := strings.CutPrefix(ref, "+"); ok && len(m.Params) > 1 {
			b.open[ref] = &openBatch{
				Batch: &Batch{
					Ref:    ref,
					Type:   m.Params[1],
					Params: m.Params[2:],
					Prefix: m.Prefix,
					Tags:   m.Tags,
				},
				parent: parent,
			}
			return nil
		}

		if ref, ok := strings.CutPrefix(ref, "-"); ok {
			ob, ok := b.open[ref]
			if !ok {
				return nil
			}
			delete(b.open, ref)

			return b.deliver(ob.parent, b.finish(ob.Batch))
		}
	}

	return b.deliver(parent, []*irc.Message{m})
}

// deliver adds msgs to the open batch parent, or returns them if there
// isn't one.
func (b *batcher) deliver(parent string, msgs []*irc.Message) []*irc.Message {
	ob, ok := b.open[parent]
	if parent == "" || !ok {
		return msgs
	}

	ob.Messages = append(ob.Messages, msgs...)
	return nil
}

// finish runs the handler for the batch's type. Messages in a batch no
// handler claims are delivered as if they'd arrived on their own.
func (b *batcher) finish(batch *Batch) []*irc.Message {
	if fn, ok := b.handlers[batch.Type]; ok {
		return fn(batch)
	}

	return batch.Messages
}
