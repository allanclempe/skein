// Command gen rebuilds the embedded price snapshot, internal/pricing/
// prices.json, from LiteLLM's price list with the conversion `skein prices
// update` uses. Run it with `go generate ./internal/pricing` or
// `make prices`.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/pricing"
)

func main() {
	url := flag.String("url", config.DefaultPricesURL, "price list to fetch")
	in := flag.String("in", "", "read the price list from this file instead of fetching it")
	out := flag.String("o", "prices.json", "file to write")
	flag.Parse()
	if err := run(*url, *in, *out); err != nil {
		fmt.Fprintf(os.Stderr, "gen: %v\n", err)
		os.Exit(1)
	}
}

func run(url, in, out string) error {
	f := &pricing.File{Source: url, UpdatedAt: time.Now().UTC().Truncate(time.Second)}
	if in != "" {
		raw, err := os.ReadFile(in)
		if err != nil {
			return err
		}
		if f.Models, err = pricing.Convert(raw); err != nil {
			return err
		}
	} else {
		got, err := pricing.Fetch(context.Background(), nil, url, "")
		if err != nil {
			return err
		}
		f.Models = got.Models
	}
	if err := pricing.WriteFile(out, f); err != nil {
		return err
	}
	return os.Chmod(out, 0o644)
}
