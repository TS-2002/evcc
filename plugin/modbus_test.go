package plugin

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util/modbus"
	gridx "github.com/grid-x/modbus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// huaweiGridBlock mirrors the shared grid block of the huawei-sun2000-hybrid
// template: 16 registers (32 bytes) starting at 37107.
var huaweiGridBlock = modbus.Block{Register: 37107, Count: 16}

func op(addr, length uint16) modbus.RegisterOperation {
	return modbus.RegisterOperation{FuncCode: gridx.FuncCodeReadHoldingRegisters, Addr: addr, Length: length}
}

// TestExtractBlock verifies that each Huawei grid register is sliced from the
// block payload at the correct offset and decodes to the expected value.
func TestExtractBlock(t *testing.T) {
	payload := make([]byte, 2*huaweiGridBlock.Count)
	// power @ 37113 (offset 12), int32 = 1234 W
	binary.BigEndian.PutUint32(payload[12:], uint32(int32(1234)))
	// imported energy @ 37121 (offset 28), uint32 = 567890
	binary.BigEndian.PutUint32(payload[28:], 567890)

	power, err := huaweiGridBlock.Extract(op(37113, 2), payload)
	require.NoError(t, err)
	powerDec, err := (modbus.Register{Type: "holding", Decode: "int32"}).DecodeFunc()
	require.NoError(t, err)
	assert.Equal(t, 1234.0, powerDec(power))

	energy, err := huaweiGridBlock.Extract(op(37121, 2), payload)
	require.NoError(t, err)
	energyDec, err := (modbus.Register{Type: "holding", Decode: "uint32"}).DecodeFunc()
	require.NoError(t, err)
	assert.Equal(t, 567890.0, energyDec(energy))
}

func TestExtractBlockBounds(t *testing.T) {
	payload := make([]byte, 2*huaweiGridBlock.Count)

	// register outside the block is rejected
	_, err := huaweiGridBlock.Extract(op(37200, 2), payload)
	require.Error(t, err)

	// short payload is rejected
	_, err = huaweiGridBlock.Extract(op(37121, 2), payload[:10])
	require.Error(t, err)
}

func TestModbusNotAvailable(t *testing.T) {
	sentinel := []byte{0xff, 0xff, 0xff, 0x7f}
	soc := []byte{0xaa, 0xaa, 0x42, 0x3a} // 46.67
	ieeeNaN := []byte{0x00, 0x00, 0x7f, 0xc0}

	reg := modbus.Register{Type: "holding", Decode: "float32nans"}
	decode, err := reg.DecodeFunc()
	require.NoError(t, err)

	m := &Modbus{reg: reg, scale: 1}
	res, err := m.value(decode, sentinel)
	require.NoError(t, err)
	require.Equal(t, 0.0, res, "sentinel decodes to 0 by default")

	m.notAvailable = true
	_, err = m.value(decode, sentinel)
	require.ErrorIs(t, err, api.ErrNotAvailable)

	res, err = m.value(decode, soc)
	require.NoError(t, err)
	require.InDelta(t, 46.67, res, 0.01)

	// only the sentinel is not available, another NaN decodes as before
	res, err = m.value(decode, ieeeNaN)
	require.NoError(t, err)
	require.Equal(t, 0.0, res)

	// an encoding without sentinel decodes NaN as before
	reg = modbus.Register{Type: "holding", Decode: "float64"}
	decode, err = reg.DecodeFunc()
	require.NoError(t, err)

	m = &Modbus{reg: reg, scale: 1, notAvailable: true}
	res, err = m.value(decode, []byte{0x7f, 0xf8, 0, 0, 0, 0, 0, 0})
	require.NoError(t, err)
	require.True(t, math.IsNaN(res))
}

func TestModbusNotAvailableRequiresNaN(t *testing.T) {
	_, err := NewModbusFromConfig(t.Context(), map[string]any{
		"uri":      "127.0.0.1:502",
		"id":       1,
		"register": map[string]any{"address": 1, "type": "holding", "decode": "float32s"},
		"nan":      false,
	})
	require.ErrorContains(t, err, "nan: false requires a *nan encoding")
}
