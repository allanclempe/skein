package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/store"
)

func newInitCmd(opts *options) *cobra.Command {
	var device string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Set up the data directory and this device's identity",
		Long: `Set up the data directory (~/.skein, $SKEIN_HOME or --home): config.toml
with this device's id, and the bare git repository holding the event log.

The device id defaults to "<short-host>-<4 hex>". Running init again keeps the
existing id and data; it fails when --device names a different id.`,
		Args:        cobra.NoArgs,
		Annotations: skipInit(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runInit(cmd, opts, device)
		},
	}
	cmd.Flags().StringVar(&device, "device", "", "device id (lowercase letters, digits and '-')")
	return cmd
}

func runInit(cmd *cobra.Command, opts *options, device string) error {
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return err
	}
	if device != "" {
		if err := config.ValidateDeviceID(device); err != nil {
			return err
		}
	}

	cfg, err := config.Load(home)
	existing := err == nil
	switch {
	case existing:
		if device != "" && device != cfg.Device.ID {
			return fmt.Errorf("%s is already initialized as device %q; it cannot be changed to %q", home, cfg.Device.ID, device)
		}
	case errors.Is(err, config.ErrNotInitialized):
		if device == "" {
			if device, err = config.GenerateDeviceID(); err != nil {
				return err
			}
		}
		cfg = &config.Config{Device: config.Device{ID: device}}
	default:
		return err
	}

	// The repository comes first: config.toml marks the directory as
	// initialized, so it is only written once the repository exists.
	if err := config.EnsureHome(home); err != nil {
		return err
	}
	if _, err := store.InitRepo(cmd.Context(), home); err != nil {
		return err
	}
	if existing {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "skein is already initialized in %s (device %s)\n", home, cfg.Device.ID)
		return err
	}
	if err := config.Save(home, cfg); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Initialized skein in %s (device %s)\n", home, cfg.Device.ID)
	return err
}
