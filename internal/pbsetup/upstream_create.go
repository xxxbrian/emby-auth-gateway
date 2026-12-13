package pbsetup

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"

	"github.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"
)

func newUpstreamCommand(app core.App) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "upstream",
		Short: "Prepare singleton upstream configuration",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newUpstreamCreateCommand(app))
	return cmd
}

func newUpstreamCreateCommand(app core.App) *cobra.Command {
	opts := controlplane.UpstreamReconfigureInput{AllowCreate: true}
	var password passwordInput
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create or update singleton upstream configuration",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			value, err := password.read(cmd)
			if err != nil {
				return err
			}
			opts.BackendPassword = value
			if err := validateUpstreamFlags(opts); err != nil {
				return err
			}
			operationCtx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			if err := bootstrapForPasswordWrite(app); err != nil {
				return err
			}
			if _, err := controlplane.ReconfigureUpstream(operationCtx, app, opts); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "configured singleton upstream")
			return nil
		},
	}
	defaults := domain.DefaultBackendClientIdentity()
	cmd.Flags().StringVar(&opts.EmbyBaseURL, "emby-url", "", "Real Emby base URL")
	cmd.Flags().StringVar(&opts.BackendUsername, "backend-username", "", "Controlled real Emby username")
	password.bind(cmd, "backend-password", "Controlled real Emby password")
	cmd.Flags().StringVar(&opts.BackendUserAgent, "backend-user-agent", defaults.UserAgent, "User-Agent sent to the backend Emby server")
	cmd.Flags().StringVar(&opts.BackendAuthorizationClient, "backend-authorization-client", defaults.Client, "Client value sent in X-Emby-Authorization")
	cmd.Flags().StringVar(&opts.BackendAuthorizationDevice, "backend-authorization-device", defaults.Device, "Device value sent in X-Emby-Authorization")
	cmd.Flags().StringVar(&opts.BackendAuthorizationVersion, "backend-authorization-version", defaults.Version, "Version value sent in X-Emby-Authorization")
	_ = cmd.MarkFlagRequired("emby-url")
	_ = cmd.MarkFlagRequired("backend-username")
	return cmd
}

func validateUpstreamFlags(input controlplane.UpstreamReconfigureInput) error {
	for name, value := range map[string]string{"--emby-url": input.EmbyBaseURL, "--backend-username": input.BackendUsername} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	if input.BackendPassword == "" {
		return fmt.Errorf("--backend-password is required")
	}
	return nil
}
