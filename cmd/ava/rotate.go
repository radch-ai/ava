package main

import (
	"bytes"
	"os"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/sqlstore"
	"github.com/radch-ai/ava/utils"
)

// newRotateMasterCmd re-wraps the vault keyset under a new master key.
func newRotateMasterCmd(logger zerolog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:   "rotate-master",
		Short: "Re-wrap the vault keyset under a new master key",
		Args:  cobra.NoArgs,
		Run: func(*cobra.Command, []string) {
			runRotateMaster(logger)
		},
	}
}

// newRotateKeysCmd mints and promotes a fresh vault data key.
func newRotateKeysCmd(logger zerolog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:   "rotate-keys",
		Short: "Mint a fresh vault data key and re-seal every entry",
		Args:  cobra.NoArgs,
		Run: func(*cobra.Command, []string) {
			runRotateKeys(logger)
		},
	}
}

// runRotateMaster re-wraps the vault keyset under a new master key,
// read from an interactive prompt (entries hidden). Afterwards boot
// the server with the new value in AVA_SECRETS_MASTER_KEY.
func runRotateMaster(logger zerolog.Logger) {
	oldKey := masterKeyFromEnv(logger, "AVA_SECRETS_MASTER_KEY")
	newKey, err := backend.PromptNewMasterKey(os.Stdin, os.Stdout)
	if err != nil {
		logger.Fatal().Err(err).Msg("Reading new master key failed")
	}
	if bytes.Equal(oldKey, newKey) {
		logger.Fatal().Msg("new master key equals the current key")
	}
	sqlDB, err := sqlstore.OpenSQLite(utils.GetEnvRequired("AVA_DB", logger))
	if err != nil {
		logger.Fatal().Err(err).Msg("Failed to open store")
	}
	defer func() { _ = sqlDB.Close() }()

	if err := backend.RotateMaster(sqlDB, oldKey, newKey); err != nil {
		logger.Fatal().Err(err).Msg("Master key rotation failed")
	}
	logger.Info().Msg("master key rotated — set AVA_SECRETS_MASTER_KEY to the new key")
}

// runRotateKeys mints and promotes a fresh vault data key and
// re-seals every stored entry under it.
func runRotateKeys(logger zerolog.Logger) {
	masterKey := masterKeyFromEnv(logger, "AVA_SECRETS_MASTER_KEY")
	sqlDB, err := sqlstore.OpenSQLite(utils.GetEnvRequired("AVA_DB", logger))
	if err != nil {
		logger.Fatal().Err(err).Msg("Failed to open store")
	}
	defer func() { _ = sqlDB.Close() }()

	resealed, err := backend.RotateKeys(sqlDB, masterKey)
	if err != nil {
		logger.Fatal().Err(err).Msg("Data key rotation failed")
	}
	logger.Info().Int("resealed", resealed).
		Msg("vault data keys rotated; every entry re-sealed")
}
