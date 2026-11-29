package circuit

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGuardConfig guards S2.0: the guard is on for every circuit with a meter unless switched off with false, a
// circuit without meter has none, single settings override the defaults
func TestGuardConfig(t *testing.T) {
	def := DefaultGuardConfig()
	assert.Equal(t, 0.10, def.Margin)
	assert.Equal(t, 5*time.Second, def.Interval)
	assert.Equal(t, 10*time.Second, def.Timeout)
	assert.Equal(t, time.Minute, def.Hold)

	for _, tc := range []struct {
		name     string
		other    any
		hasMeter bool
		on       bool
		err      bool
	}{
		{"unset with meter", nil, true, true, false},
		{"unset without meter", nil, false, false, false},
		{"true", true, true, true, false},
		{"false", false, true, false, false},
		{"false as string", "false", true, false, false},
		{"settings", map[string]any{"margin": 0.05, "interval": "2s", "devicetimeout": "1s"}, true, true, false},
		{"settings without meter", map[string]any{"margin": 0.05}, false, false, false},
		{"negative margin", map[string]any{"margin": -0.1}, true, false, true},
		{"device timeout not below interval", map[string]any{"devicetimeout": "5s"}, true, false, true},
		{"timeout below two intervals", map[string]any{"timeout": "9s"}, true, false, true},
		{"hold below interval", map[string]any{"hold": "4s"}, true, false, true},
		{"margin as percent", map[string]any{"margin": 10}, true, false, true},
		{"margin over half", map[string]any{"margin": 0.6}, true, false, true},
		{"band", map[string]any{"band": true}, true, true, false},
		{"invalid", 42, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := guardConfig(tc.other, tc.hasMeter)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.on, cfg != nil)
		})
	}

	cfg, err := guardConfig(map[string]any{"margin": 0.05, "interval": "2s", "devicetimeout": "1s"}, true)
	require.NoError(t, err)
	assert.Equal(t, 0.05, cfg.Margin)
	assert.Equal(t, 2*time.Second, cfg.Interval)
	assert.Equal(t, time.Second, cfg.DeviceTimeout)
	assert.Equal(t, def.Hold, cfg.Hold, "unset settings keep the default")
}
