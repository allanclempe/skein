package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/pricing"
)

func newPricesCmd(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "prices",
		Short: "Show and update the model price table",
		Long: `skein estimates the cost of usage a harness reported no cost for at read
time, from a price table in USD per million tokens (ADR 0014): a snapshot of
LiteLLM's prices built into skein, the newer ~/.skein/prices.json that
` + "`skein prices update`" + ` fetched (model by model), and [prices."<model>"]
overrides in config.toml over both. Nothing is fetched in the background.`,
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(newPricesUpdateCmd(opts), newPricesShowCmd(opts), newPricesListCmd(opts))
	return cmd
}

// loadPrices loads the price table of the data directory the global flags
// name, with config.toml's overrides.
func loadPrices(opts *options) (*pricing.Table, error) {
	home, cfg, err := loadConfig(opts)
	if err != nil {
		return nil, err
	}
	if cfg.PricesErr != nil {
		return nil, cfg.PricesErr
	}
	return pricing.Load(home, cfg.Prices)
}

func loadConfig(opts *options) (string, *config.Config, error) {
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return "", nil, err
	}
	cfg, err := config.Load(home)
	if err != nil {
		return "", nil, err
	}
	return home, cfg, nil
}

func newPricesUpdateCmd(opts *options) *cobra.Command {
	var (
		url     string
		jsonOut bool
	)
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Fetch current prices from LiteLLM into ~/.skein/prices.json",
		Long: `Fetch LiteLLM's model_prices_and_context_window.json, keep the coding models
(Claude, GPT, o-series, codex, Gemini) and write their prices to
~/.skein/prices.json atomically. The source is --url, else prices_url in
config.toml (for a mirror or proxy), else LiteLLM on GitHub. When the source
has not changed since the last update (304 Not Modified), the file is left
as it is. A list with a negative price is rejected.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, cfg, err := loadConfig(opts)
			if err != nil {
				return err
			}
			if url == "" {
				url = cfg.PricesSource()
			} else if err := config.ValidatePricesURL(url); err != nil {
				return fmt.Errorf("--url: %w", err)
			}
			res, err := pricing.Update(cmd.Context(), nil, home, url, time.Now())
			if err != nil {
				return err
			}
			if cfg.PricesErr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "skein: warning: %v\n", cfg.PricesErr)
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				return writeJSON(out, res)
			}
			if res.NotModified {
				_, err = fmt.Fprintf(out, "Prices are up to date (%d models from %s).\n", res.Models, res.URL)
				return err
			}
			_, err = fmt.Fprintf(out, "Updated %d model prices from %s into %s.\n", res.Models, res.URL, res.Path)
			return err
		},
	}
	cmd.Flags().StringVar(&url, "url", "", "price list to fetch (default prices_url in config.toml, else LiteLLM)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print the result as JSON")
	return cmd
}

// shownPrice is what `prices show --json` prints.
type shownPrice struct {
	Query string `json:"query"`
	pricing.Entry
}

func newPricesShowCmd(opts *options) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "show <model>",
		Short: "Show the price of a model, as a harness names it",
		Long: `Show the price skein uses for a model, in USD per million tokens. The name
is matched as harnesses write it: in any case, with or without a provider
prefix, a [1m] or :thinking suffix, or a date suffix.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tbl, err := loadPrices(opts)
			if err != nil {
				return err
			}
			e, ok := tbl.Lookup(args[0])
			if !ok {
				return fmt.Errorf("no price for model %q: run `skein prices update`, or set [prices.%q] in config.toml", args[0], args[0])
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				return writeJSON(out, shownPrice{Query: args[0], Entry: e})
			}
			tw := newTable(out)
			fmt.Fprintf(tw, "Model:\t%s\n", e.Model)
			fmt.Fprintf(tw, "Source:\t%s\n", e.Origin)
			fmt.Fprintf(tw, "Input:\t%s\n", perMillion(e.Input))
			fmt.Fprintf(tw, "Output:\t%s\n", perMillion(e.Output))
			fmt.Fprintf(tw, "Cache read:\t%s\n", perMillion(e.CacheRead))
			fmt.Fprintf(tw, "Cache write:\t%s\n", perMillion(e.CacheWrite))
			fmt.Fprintf(tw, "Cache write 1h:\t%s\n", perMillionOrNone(e.CacheWrite1h))
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print the price as JSON")
	return cmd
}

func newPricesListCmd(opts *options) *cobra.Command {
	var (
		filter  string
		jsonOut bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the models of the price table",
		Long:  "List every model of the price table with its prices in USD per million tokens and where they come from.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			tbl, err := loadPrices(opts)
			if err != nil {
				return err
			}
			entries := []pricing.Entry{}
			needle := strings.ToLower(filter)
			for _, e := range tbl.Entries() {
				if strings.Contains(e.Model, needle) {
					entries = append(entries, e)
				}
			}
			out := cmd.OutOrStdout()
			if jsonOut {
				return writeJSON(out, entries)
			}
			if len(entries) == 0 {
				_, err := fmt.Fprintln(out, "No models match.")
				return err
			}
			return writePriceTable(out, entries)
		},
	}
	cmd.Flags().StringVar(&filter, "filter", "", "only models whose name contains this text")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print the models as JSON")
	return cmd
}

func writePriceTable(w io.Writer, entries []pricing.Entry) error {
	tw := newTable(w)
	fmt.Fprintln(tw, "MODEL\tINPUT\tOUTPUT\tCACHE READ\tCACHE WRITE\tCACHE WRITE 1H\tSOURCE")
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Model, perMillion(e.Input), perMillion(e.Output),
			perMillion(e.CacheRead), perMillion(e.CacheWrite), perMillionOrNone(e.CacheWrite1h), e.Origin)
	}
	return tw.Flush()
}

// perMillion prints a price per million tokens with as many decimals as it
// needs.
func perMillion(usd float64) string {
	return "$" + strconv.FormatFloat(usd, 'f', -1, 64)
}

func perMillionOrNone(usd *float64) string {
	if usd == nil {
		return none
	}
	return perMillion(*usd)
}
