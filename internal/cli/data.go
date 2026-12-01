package cli

import (
	"context"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/task"
)

// data is the opened data directory: the event log and its index.
type data struct {
	home  string
	store *store.Store
	index *index.Index
}

// openData opens the event log and the index of the data directory the
// global flags name. The caller closes it.
func openData(ctx context.Context, opts *options) (*data, error) {
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return nil, err
	}
	s, err := store.Open(home)
	if err != nil {
		return nil, err
	}
	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		return nil, err
	}
	return &data{home: home, store: s, index: ix}, nil
}

func (d *data) Close() error { return d.index.Close() }

// tasks returns the task service over d.
func (d *data) tasks() *task.Service { return task.New(d.store, d.index) }
