package gateway

import (
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/gateway/internal/agent"
)

// NewWithModelFactory is test-only: New plus a lane model factory, so
// package tests run against an in-process double without Eino model
// types on Config.
func NewWithModelFactory(cfg *Config, logger zerolog.Logger, factory agent.ModelFactory) (*Gateway, error) {
	if cfg == nil {
		cfg = &Config{}
	}
	return newGateway(cfg, logger, factory)
}
