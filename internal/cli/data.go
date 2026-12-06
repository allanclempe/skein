package cli

import (
	"context"
	"fmt"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/pricing"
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

// tasks returns the task service over d, without cost estimates.
func (d *data) tasks() *task.Service { return task.New(d.store, d.index) }

// pricedTasks returns the task service over d, estimating the cost of
// usage harnesses reported none for from the price table (ADR 0014), loaded
// on every call so a price added to config.toml or fetched by
// `skein prices update` applies straight away.
//
// A broken prices.json or [prices] override never fails it (ADR 0015):
// warning then says what was ignored, and estimates come from the embedded
// snapshot alone, or are left unknown when even that cannot be loaded.
func (d *data) pricedTasks() (s *task.Service, warning error, err error) {
	cfg, err := config.Load(d.home)
	if err != nil {
		return nil, nil, err
	}
	s = d.tasks()
	s.IgnoredBranches = cfg.Resolve.IgnoredBranches()
	indexPrompts := cfg.Index.IndexPromptsEnabled()
	s.IndexPrompts = &indexPrompts
	prices, warning := loadPricesLeniently(d.home, cfg)
	if prices != nil {
		s.Estimate = task.TableEstimator(prices)
	}
	return s, warning, nil
}

// loadPricesLeniently loads the full price table, else the embedded
// snapshot, else none; warning says why it fell back.
func loadPricesLeniently(home string, cfg *config.Config) (*pricing.Table, error) {
	warning := cfg.PricesErr
	if warning == nil {
		prices, err := pricing.Load(home, cfg.Prices)
		if err == nil {
			return prices, nil
		}
		warning = err
	}
	prices, err := pricing.LoadEmbedded()
	if err != nil {
		return nil, fmt.Errorf("%w; the built-in price table cannot be read either (%v), so costs without a reported price show as ?", warning, err)
	}
	return prices, fmt.Errorf("%w; estimating from the built-in price table only", warning)
}
