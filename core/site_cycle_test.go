package core

import (
	"encoding/json"
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/core/keys"
	"github.com/evcc-io/evcc/util"
	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPublishCycle(t *testing.T) {
	ch := make(chan util.Param, 2)
	site := &Site{log: util.NewLogger("foo"), valueChan: ch}

	var state siteState
	state.gridPower = 1200
	site.publishCycle(state)

	p := <-ch
	require.Equal(t, keys.Cycle, p.Key)
	c := p.Val.(cycleState)
	assert.Equal(t, uint64(1), c.Cycle)
	assert.Equal(t, 1200.0, c.GridPower)
	assert.Nil(t, c.BatterySoc, "no battery")

	// with battery: one message, counter increments
	site.batteryMeters = []config.Device[api.Meter]{config.NewStaticDevice(config.Named{Name: "bat"}, api.Meter(nil))}
	state.battery.Power = -800
	state.battery.Soc = 55
	site.publishCycle(state)

	c = (<-ch).Val.(cycleState)
	assert.Equal(t, uint64(2), c.Cycle)

	b, err := c.MarshalBytes()
	require.NoError(t, err)

	var res map[string]any
	require.NoError(t, json.Unmarshal(b, &res))
	assert.Equal(t, 2.0, res["cycle"])
	assert.Equal(t, 1200.0, res["gridPower"])
	assert.Equal(t, -800.0, res["batteryPower"])
	assert.Equal(t, 55.0, res["batterySoc"])

	// single message for MQTT
	var _ api.BytesMarshaler = c
}
