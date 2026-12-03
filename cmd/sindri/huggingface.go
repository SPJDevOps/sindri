package main

import (
	"fmt"
	"net/http"
	"os"

	"github.com/spf13/cobra"
)

func newHuggingFaceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "huggingface",
		Short: "Administer the Hugging Face adapter of a running server",
	}
	cmd.AddCommand(newRotateSigningKeyCmd())
	return cmd
}

func newRotateSigningKeyCmd() *cobra.Command {
	var server string
	var revoke bool
	def := os.Getenv("SINDRI_SERVER")
	if def == "" {
		def = "http://localhost:8080"
	}
	cmd := &cobra.Command{
		Use:   "rotate-signing-key",
		Short: "Make a new key the one that signs Hugging Face upload URLs",
		Long: `Rotate the key that signs Hugging Face upload URLs (ADR 37).

A new key is created and signs from now on. The keys before it keep verifying
for longer than any URL they signed can live, so an upload in flight is not
failed, and are deleted by a later rotation once that time has passed. The
worker rotates monthly by itself.

If a key may have leaked, add --revoke-previous: every earlier key is deleted at
once, so a URL signed with the leaked one stops working, and so does every other
URL already handed out. Uploads in flight fail and the client starts them again.
The credential is $SINDRI_TOKEN and must be an administrator's.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := gcClient{server: server, token: os.Getenv("SINDRI_TOKEN"), out: cmd.OutOrStdout()}
			path := "/api/v1/huggingface/signing-key/rotate"
			if revoke {
				path += "?revoke_previous=true"
			}
			var res struct {
				KeyID   string `json:"key_id"`
				Keys    int    `json:"keys"`
				Removed int64  `json:"removed"`
			}
			if err := c.call(cmd.Context(), http.MethodPost, path, http.StatusOK, &res); err != nil {
				return err
			}
			fmt.Fprintf(c.out, "signing key %s is current; %d keys verify, %d removed\n", res.KeyID, res.Keys, res.Removed)
			return nil
		},
	}
	cmd.Flags().BoolVar(&revoke, "revoke-previous", false, "delete every earlier key at once, for a key that leaked")
	cmd.Flags().StringVar(&server, "server", def, "server URL (default $SINDRI_SERVER or http://localhost:8080)")
	return cmd
}
