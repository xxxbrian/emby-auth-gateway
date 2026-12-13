package pbsetup

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
)

type userOptions struct {
	GatewayUsername string
	GatewayPassword string
	SyntheticUserID string
}

func newUserCommand(app core.App) *cobra.Command {
	var opts userOptions
	var password passwordInput
	cmd := &cobra.Command{
		Use:   "user",
		Short: "Create or update a gateway user",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			value, err := password.read(cmd)
			if err != nil {
				return err
			}
			opts.GatewayPassword = value
			if err := opts.validate(); err != nil {
				return err
			}
			operationCtx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			if err := bootstrapForPasswordWrite(app); err != nil {
				return err
			}
			if err := runUser(operationCtx, app, opts); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "configured gateway user %q\n", opts.GatewayUsername)
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.GatewayUsername, "gateway-username", "", "Gateway username exposed to Emby clients")
	password.bind(cmd, "gateway-password", "Gateway user password")
	cmd.Flags().StringVar(&opts.SyntheticUserID, "synthetic-user-id", "", "Optional Emby user ID (32 lowercase hex characters on create)")
	_ = cmd.MarkFlagRequired("gateway-username")
	return cmd
}

func (o userOptions) validate() error {
	for name, value := range map[string]string{"--gateway-username": o.GatewayUsername, "--gateway-password": o.GatewayPassword} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	return nil
}

func runUser(ctx context.Context, app core.App, opts userOptions) error {
	return controlplane.UpsertUser(ctx, app, controlplane.UpsertUserInput{
		Username:        opts.GatewayUsername,
		Password:        opts.GatewayPassword,
		SyntheticUserID: opts.SyntheticUserID,
	})
}
