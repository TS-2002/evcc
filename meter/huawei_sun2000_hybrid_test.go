package meter

import (
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/andig/mbserver"
	"github.com/evcc-io/evcc/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	huaweiRegGridCharge = 47087
	huaweiRegForceMode  = 47100
)

type huaweiWrite struct {
	addr  uint16
	value uint16
}

// huaweiHandler serves holding register reads as zero and records single register writes
type huaweiHandler struct {
	mbserver.RequestHandler
	mu     sync.Mutex
	writes []huaweiWrite
}

func (h *huaweiHandler) HandleHoldingRegisters(req *mbserver.HoldingRegistersRequest) ([]uint16, error) {
	if !req.IsWrite {
		return make([]uint16, req.Quantity), nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if len(req.Args) == 1 {
		h.writes = append(h.writes, huaweiWrite{req.Addr, req.Args[0]})
	}

	return req.Args, nil
}

// take returns and clears the recorded single register writes
func (h *huaweiHandler) take() []huaweiWrite {
	h.mu.Lock()
	defer h.mu.Unlock()

	res := h.writes
	h.writes = nil
	return res
}

// shared mock server: mbserver.Stop() races its accept goroutine, so the server is started once and never stopped
var (
	huaweiOnce sync.Once
	huaweiPort int
	huaweiSrvH = &huaweiHandler{RequestHandler: new(mbserver.DummyHandler)}
)

func huaweiTestBattery(t *testing.T, forceACCharging bool) (api.Meter, *huaweiHandler) {
	t.Helper()

	huaweiOnce.Do(func() {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		srv, err := mbserver.New(huaweiSrvH)
		require.NoError(t, err)
		require.NoError(t, srv.Start(l))

		huaweiPort = l.Addr().(*net.TCPAddr).Port
	})

	m, err := NewFromConfig(t.Context(), "template", map[string]any{
		"template":          "huawei-sun2000-hybrid",
		"usage":             "battery",
		"modbus":            "tcpip",
		"host":              "127.0.0.1",
		"port":              huaweiPort,
		"id":                1,
		"maxchargepower":    5000,
		"maxdischargepower": 5000,
		"forceaccharging":   strconv.FormatBool(forceACCharging),
	})
	require.NoError(t, err)

	huaweiSrvH.take()

	return m, huaweiSrvH
}

// huaweiWriteIndex returns the position of the first write of value to addr, -1 if missing
func huaweiWriteIndex(writes []huaweiWrite, addr, value uint16) int {
	return slices.Index(writes, huaweiWrite{addr, value})
}

// huaweiWritesTo reports whether any write went to addr
func huaweiWritesTo(writes []huaweiWrite, addr uint16) bool {
	return slices.ContainsFunc(writes, func(w huaweiWrite) bool { return w.addr == addr })
}

func TestHuaweiSun2000HybridGridChargeMode(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run("forceaccharging "+strconv.FormatBool(force), func(t *testing.T) {
			m, h := huaweiTestBattery(t, force)

			bc, ok := api.Cap[api.BatteryController](m)
			require.True(t, ok)

			require.NoError(t, bc.SetBatteryMode(api.BatteryCharge))
			writes := h.take()

			enable := huaweiWriteIndex(writes, huaweiRegGridCharge, 1)
			require.NotEqual(t, -1, enable, "charge enables grid charging")
			assert.Less(t, enable, huaweiWriteIndex(writes, huaweiRegForceMode, 1), "grid charging enabled before the forced charge")

			require.NoError(t, bc.SetBatteryMode(api.BatteryNormal))
			writes = h.take()

			require.NotEqual(t, -1, huaweiWriteIndex(writes, huaweiRegForceMode, 0), "normal stops the forced mode")
			assert.False(t, huaweiWritesTo(writes, huaweiRegGridCharge), "normal leaves grid charging unchanged")
		})
	}
}

func TestHuaweiSun2000HybridGridChargePower(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run("forceaccharging "+strconv.FormatBool(force), func(t *testing.T) {
			m, h := huaweiTestBattery(t, force)

			bpc, ok := api.Cap[api.BatteryPowerController](m)
			require.True(t, ok)

			for _, tc := range []struct {
				power  float64
				enable bool
			}{
				{-3000, true},
				{0, false},
				{2000, false},
			} {
				require.NoError(t, bpc.SetBatteryPower(tc.power))
				writes := h.take()

				if !tc.enable {
					assert.False(t, huaweiWritesTo(writes, huaweiRegGridCharge), "power %.0f", tc.power)
					continue
				}

				enable := huaweiWriteIndex(writes, huaweiRegGridCharge, 1)
				require.NotEqual(t, -1, enable, "power %.0f", tc.power)
				mode := slices.IndexFunc(writes, func(w huaweiWrite) bool { return w.addr == huaweiRegForceMode })
				assert.Less(t, enable, mode, "grid charging enabled before the forced mode")
			}
		})
	}
}
