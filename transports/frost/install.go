package frost

import (
	"os"

	schemas "github.com/maximhq/bifrost/core/schemas"
	bifrostServer "github.com/maximhq/bifrost/transports/v2/bifrost-http/server"
	"github.com/maximhq/bifrost/transports/v2/frost/keyhealth"
)

// Install registers the companion's extension points on server. It must run before
// server.Bootstrap. It reads its settings from the environment and does nothing when
// the companion is disabled (FROST_KEY_HEALTH=false).
func Install(server *bifrostServer.BifrostHTTPServer, logger schemas.Logger) {
	settings := SettingsFromEnv(os.LookupEnv)
	if !settings.Enabled {
		return
	}
	apply(server, logger, settings)
	if logger != nil {
		logger.Info("ai-frost companion enabled: key health holds, affinity=%v fanout=%d", settings.Affinity, settings.AffinityFanout)
	}
}

// apply wires a tracker built from settings into server. Split from Install so tests
// can exercise it without touching the process environment.
func apply(server *bifrostServer.BifrostHTTPServer, logger schemas.Logger, settings Settings) *keyhealth.Tracker {
	tracker := keyhealth.NewTracker(settings.Health)
	server.KeyPoolFilter = tracker.Filter
	if settings.Affinity {
		server.KeySelector = tracker.Selector(settings.AffinityFanout)
	}
	server.ExtraLLMPlugins = append(server.ExtraLLMPlugins, keyhealth.NewPlugin(tracker, keyhealth.PluginOptions{
		Affinity: settings.Affinity,
		Logger:   logger,
	}))
	return tracker
}
