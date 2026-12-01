package meter

import (
	"encoding/binary"
	"maps"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sunspec "github.com/andig/gosunspec"
	"github.com/andig/gosunspec/memory"
	"github.com/andig/gosunspec/models/model124"
	"github.com/andig/gosunspec/models/model160"
	"github.com/andig/mbserver"
	"github.com/benbjohnson/clock"
	"github.com/evcc-io/evcc/api"
	"github.com/evcc-io/evcc/util/templates"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

// regWrite is one register write: start address and values
type regWrite struct {
	addr uint16
	args []uint16
}

// regHandler serves holding registers from a map and records the writes
type regHandler struct {
	mbserver.RequestHandler
	mu      sync.Mutex
	regs    map[uint16]uint16
	writes  []regWrite
	onWrite func(regWrite)
}

func (h *regHandler) HandleHoldingRegisters(req *mbserver.HoldingRegistersRequest) ([]uint16, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if req.IsWrite {
		w := regWrite{req.Addr, slices.Clone(req.Args)}
		for i, v := range req.Args {
			h.regs[req.Addr+uint16(i)] = v
		}
		h.writes = append(h.writes, w)
		if h.onWrite != nil {
			h.onWrite(w)
		}
		return req.Args, nil
	}

	res := make([]uint16, req.Quantity)
	for i := range res {
		res[i] = h.regs[req.Addr+uint16(i)]
	}
	return res, nil
}

// take returns and clears the recorded writes
func (h *regHandler) take() []regWrite {
	h.mu.Lock()
	defer h.mu.Unlock()
	res := h.writes
	h.writes = nil
	return res
}

// startRegServer serves the registers on a free local port. mbserver.Stop() races its accept goroutine, the server
// is never stopped.
func startRegServer(t *testing.T, regs map[uint16]uint16) (*regHandler, int) {
	t.Helper()

	h := &regHandler{RequestHandler: new(mbserver.DummyHandler), regs: regs}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv, err := mbserver.New(h)
	require.NoError(t, err)
	require.NoError(t, srv.Start(l))

	return h, l.Addr().(*net.TCPAddr).Port
}

func float32sRegs(v float32) []uint16 {
	b := math.Float32bits(v)
	return []uint16{uint16(b), uint16(b >> 16)}
}

func addrs(writes []regWrite) []uint16 {
	var res []uint16
	for _, w := range writes {
		res = append(res, w.addr)
	}
	return res
}

func written(writes []regWrite, addr uint16) []uint16 {
	for _, w := range writes {
		if w.addr == addr {
			return w.args
		}
	}
	return nil
}

func powerControlMeter(t *testing.T, template string, port int, extra map[string]any) api.Meter {
	t.Helper()

	cfg := map[string]any{
		"template":            template,
		"usage":               "battery",
		"modbus":              "tcpip",
		"host":                "127.0.0.1",
		"port":                port,
		"id":                  1,
		"maxchargepower":      4000,
		"maxdischargepower":   4500,
		"batterypowercontrol": true,
	}
	for k, v := range extra {
		cfg[k] = v
	}

	m, err := NewFromConfig(t.Context(), "template", cfg)
	require.NoError(t, err)

	r, ok := api.Cap[api.BatteryRefresher](m)
	require.True(t, ok, "refreshed by the control cycle")
	require.Positive(t, r.BatteryTimeout())

	return m
}

func TestHuaweiPowerControl(t *testing.T) {
	h, port := startRegServer(t, map[uint16]uint16{
		37047: 7000, // rated charge, uint32 low word
		37049: 5000, // rated discharge
	})

	m := powerControlMeter(t, "huawei-sun2000-hybrid", port, nil)
	r, _ := api.Cap[api.BatteryRefresher](m)
	assert.Equal(t, time.Minute, r.BatteryTimeout(), "forced period")

	bpc, ok := api.Cap[api.BatteryPowerController](m)
	require.True(t, ok)
	h.take()

	// grid charging is its own setter, the only writer of 47087: no dimming
	gc, ok := api.Cap[api.BatteryGridChargeController](m)
	require.True(t, ok)
	assert.False(t, api.HasCap[api.Dimmer](m), "dim writes 47087 as well")

	require.NoError(t, gc.SetBatteryGridCharge(true))
	assert.Equal(t, []regWrite{{47087, []uint16{1}}}, h.take())
	require.NoError(t, gc.SetBatteryGridCharge(false))
	assert.Equal(t, []regWrite{{47087, []uint16{0}}}, h.take())

	// charge: the setpoint sequence leaves grid charging alone
	require.NoError(t, bpc.SetBatteryPower(-3000))
	w := h.take()
	assert.Equal(t, []uint16{47247, 47249, 47083, 47246, 47100}, addrs(w))
	assert.Equal(t, []uint16{0, 3000}, written(w, 47247))
	assert.Equal(t, []uint16{0, 0}, written(w, 47249))
	assert.Equal(t, []uint16{1}, written(w, 47083))
	assert.Equal(t, []uint16{1}, written(w, 47100))

	// discharge, clamped to maxdischargepower
	require.NoError(t, bpc.SetBatteryPower(9000))
	w = h.take()
	assert.Equal(t, []uint16{47247, 47249, 47083, 47246, 47100}, addrs(w))
	assert.Equal(t, []uint16{0, 4500}, written(w, 47249))
	assert.Equal(t, []uint16{2}, written(w, 47100))

	// 0 W holds: forced charge with 0 W
	require.NoError(t, bpc.SetBatteryPower(0))
	w = h.take()
	assert.Equal(t, []uint16{0, 0}, written(w, 47247))
	assert.Equal(t, []uint16{1}, written(w, 47100))

	// fractions are rounded instead of truncated
	require.NoError(t, bpc.SetBatteryPower(-1234.5))
	assert.Equal(t, []uint16{0, 1235}, written(h.take(), 47247))
	require.NoError(t, bpc.SetBatteryPower(-1234.4))
	assert.Equal(t, []uint16{0, 1234}, written(h.take(), 47247))
	require.NoError(t, bpc.SetBatteryPower(2000.5))
	assert.Equal(t, []uint16{0, 2001}, written(h.take(), 47249))
	require.NoError(t, bpc.SetBatteryPower(0.4))
	w = h.take()
	assert.Equal(t, []uint16{0, 0}, written(w, 47249))
	// the mode follows the rounded power: 0.4 W holds with forced charge
	assert.Equal(t, []uint16{1}, written(w, 47100))
	require.NoError(t, bpc.SetBatteryPower(0.6))
	assert.Equal(t, []uint16{2}, written(h.take(), 47100))

	// equal in whole watts: not written again
	require.NoError(t, bpc.SetBatteryPower(0.9))
	assert.Empty(t, h.take())

	// neither does the charge mode
	bc, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)
	require.NoError(t, bc.SetBatteryMode(api.BatteryCharge))
	assert.NotContains(t, addrs(h.take()), uint16(47087))

	// a held forced mode is refreshed by its command alone, a hold mode not at all
	ctrl, ok := r.(*batteryControl)
	require.True(t, ok)
	clk := clock.NewMock()
	ctrl.clock = clk

	for _, tc := range []struct {
		mode   api.BatteryMode
		writes []regWrite
	}{
		{api.BatteryCharge, []regWrite{{47100, []uint16{1}}}},
		{api.BatteryDischarge, []regWrite{{47100, []uint16{2}}}},
		{api.BatteryHoldDischarge, nil},
		{api.BatteryHoldCharge, nil},
	} {
		require.NoError(t, bc.SetBatteryMode(tc.mode))
		h.take()
		clk.Add(20 * time.Second)
		require.NoError(t, r.RefreshBattery())
		assert.Equal(t, tc.writes, h.take(), "%s", tc.mode)
	}

	// a setpoint is refreshed in full
	require.NoError(t, bpc.SetBatteryPower(-1000))
	h.take()
	clk.Add(20 * time.Second)
	require.NoError(t, r.RefreshBattery())
	assert.Equal(t, []uint16{47247, 47249, 47083, 47246, 47100}, addrs(h.take()))
}

func TestSolarEdgePowerControl(t *testing.T) {
	regs := map[uint16]uint16{0xE004: 4} // remote control
	for addr, v := range map[uint16]float32{0xE144: 5000, 0xE146: 5000} {
		r := float32sRegs(v)
		regs[addr], regs[addr+1] = r[0], r[1]
	}
	h, port := startRegServer(t, regs)

	m := powerControlMeter(t, "solaredge-hybrid", port, nil)

	bpc, ok := api.Cap[api.BatteryPowerController](m)
	require.True(t, ok)
	h.take()

	// the limits first, the command mode last
	require.NoError(t, bpc.SetBatteryPower(-2000))
	w := h.take()
	assert.Equal(t, []uint16{0xE00A, 0xE00B, 0xE00E, 0xE010, 0xE00D}, addrs(w))
	assert.Equal(t, []uint16{7}, written(w, 0xE00A))
	assert.Equal(t, []uint16{60, 0}, written(w, 0xE00B))
	assert.Equal(t, float32sRegs(2000), written(w, 0xE00E))
	assert.Equal(t, float32sRegs(0), written(w, 0xE010))
	assert.Equal(t, []uint16{3}, written(w, 0xE00D))

	// discharge, clamped to maxdischargepower; no charging while the mode changes
	require.NoError(t, bpc.SetBatteryPower(9000))
	w = h.take()
	assert.Equal(t, float32sRegs(0), written(w, 0xE00E))
	assert.Equal(t, float32sRegs(4500), written(w, 0xE010))
	assert.Equal(t, []uint16{4}, written(w, 0xE00D))

	// charge clamped to maxchargepower
	require.NoError(t, bpc.SetBatteryPower(-9000))
	w = h.take()
	assert.Equal(t, float32sRegs(4000), written(w, 0xE00E))

	// 0 W holds: self-consumption with both limits at 0
	require.NoError(t, bpc.SetBatteryPower(0))
	w = h.take()
	assert.Equal(t, float32sRegs(0), written(w, 0xE00E))
	assert.Equal(t, float32sRegs(0), written(w, 0xE010))
	assert.Equal(t, []uint16{7}, written(w, 0xE00D))

	// AC charge policy: always allowed or disabled
	gc, ok := api.Cap[api.BatteryGridChargeController](m)
	require.True(t, ok)
	require.NoError(t, gc.SetBatteryGridCharge(true))
	assert.Equal(t, []regWrite{{0xE005, []uint16{1}}}, h.take())
	require.NoError(t, gc.SetBatteryGridCharge(false))
	assert.Equal(t, []regWrite{{0xE005, []uint16{0}}}, h.take())

	// without remote control: an error, nothing written
	h.mu.Lock()
	h.regs[0xE004] = 1
	h.mu.Unlock()
	err := bpc.SetBatteryPower(1000)
	require.ErrorContains(t, err, "remote control is off")
	assert.Empty(t, h.take())
}

// vertoServer serves a SunSpec device with models 1, 124 and 160 at 40000: WChaMax 18176 W, rates in 0.01 %
func vertoServer(t *testing.T) (*regHandler, int, []byte, uint16) {
	t.Helper()

	slab, err := memory.NewSlabBuilder().
		AddModel(model124.ModelID).
		AddModel(model160.ModelID).AddRepeat(model160.ModelID).AddRepeat(model160.ModelID).AddRepeat(model160.ModelID).AddRepeat(model160.ModelID).AddRepeat(model160.ModelID).
		Build()
	require.NoError(t, err)

	arr, err := memory.Open(slab)
	require.NoError(t, err)
	block := arr.Collect(sunspec.AllDevices)[0].MustModel(sunspec.ModelId(model124.ModelID)).MustBlock(0)
	block.MustPoint(model124.WChaMax_SF).SetScaleFactor(0)
	block.MustPoint(model124.InOutWRte_SF).SetScaleFactor(-2)
	block.MustPoint(model124.WChaMax).SetUint16(18176)
	require.NoError(t, block.Write(model124.WChaMax_SF, model124.InOutWRte_SF, model124.WChaMax))

	// first register of model 124's points
	var base uint16
	for i := 0; i+3 < len(slab); i += 2 {
		if binary.BigEndian.Uint16(slab[i:]) == uint16(model124.ModelID) && binary.BigEndian.Uint16(slab[i+2:]) == 24 {
			base = 40000 + uint16(i/2) + 2
			break
		}
	}
	require.NotZero(t, base)

	h, port := startRegServer(t, sunspecRegs(slab))
	return h, port, slab, base
}

func TestPowerControlOff(t *testing.T) {
	for _, template := range []string{"huawei-sun2000-hybrid", "solaredge-hybrid", "fronius-vertoplus"} {
		var port int
		if template == "fronius-vertoplus" {
			_, port, _, _ = vertoServer(t) // connects at creation
		} else {
			_, port = startRegServer(t, map[uint16]uint16{})
		}

		m, err := NewFromConfig(t.Context(), "template", map[string]any{
			"template":          template,
			"usage":             "battery",
			"modbus":            "tcpip",
			"host":              "127.0.0.1",
			"port":              port,
			"id":                1,
			"maxchargepower":    4000,
			"maxdischargepower": 4500,
		})
		require.NoError(t, err, template)

		assert.False(t, api.HasCap[api.BatteryPowerController](m), template)
		assert.False(t, api.HasCap[api.BatteryRefresher](m), template)
		assert.False(t, api.HasCap[api.BatteryGridChargeController](m), template)
		if template == "huawei-sun2000-hybrid" {
			assert.True(t, api.HasCap[api.Dimmer](m), "dim as upstream")
		}
	}
}

// sunspecRegs lays out a SunSpec device at 40000
func sunspecRegs(slab []byte) map[uint16]uint16 {
	res := make(map[uint16]uint16)
	for i := 0; i+1 < len(slab); i += 2 {
		res[40000+uint16(i/2)] = binary.BigEndian.Uint16(slab[i:])
	}
	return res
}

func TestVertoPowerControl(t *testing.T) {
	h, port, slab, base := vertoServer(t)

	// the device as written so far
	type state struct {
		mode    uint16
		in, out int16
		rvrt    uint16
		chaGri  uint16
	}
	read := func() state {
		h.mu.Lock()
		raw := make([]byte, len(slab))
		for i := 0; i+1 < len(raw); i += 2 {
			binary.BigEndian.PutUint16(raw[i:], h.regs[40000+uint16(i/2)])
		}
		h.mu.Unlock()

		arr, err := memory.Open(raw)
		require.NoError(t, err)
		b := arr.Collect(sunspec.AllDevices)[0].MustModel(sunspec.ModelId(model124.ModelID)).MustBlock(0)
		require.NoError(t, b.Read())

		return state{
			mode:   uint16(b.MustPoint(model124.StorCtl_Mod).Bitfield16()),
			in:     b.MustPoint(model124.InWRte).Int16(),
			out:    b.MustPoint(model124.OutWRte).Int16(),
			rvrt:   b.MustPoint(model124.InOutWRte_RvrtTms).Uint16(),
			chaGri: uint16(b.MustPoint(model124.ChaGriSet).Enum16()),
		}
	}

	// model 124 point offsets as written: RvrtTms 13, ChaGriSet 15, InWRte 11, OutWRte 10, StorCtl_Mod 3
	order := func(w []regWrite) []uint16 {
		var res []uint16
		for _, a := range addrs(w) {
			res = append(res, a-base)
		}
		return res
	}

	m := powerControlMeter(t, "fronius-vertoplus", port, map[string]any{"maxchargepower": 17500, "maxdischargepower": 16700})

	bpc, ok := api.Cap[api.BatteryPowerController](m)
	require.True(t, ok)
	h.take()

	// grid charging is its own setter
	gc, ok := api.Cap[api.BatteryGridChargeController](m)
	require.True(t, ok)
	require.NoError(t, gc.SetBatteryGridCharge(true))
	assert.Equal(t, []uint16{15}, order(h.take()))
	assert.Equal(t, uint16(1), read().chaGri)

	for _, tc := range []struct {
		power   float64
		mode    uint16
		in, out int16
	}{
		{1000, 1, -550, 0},     // 1000 W = 5.50 % of 18176 W, not 6 %
		{-2000, 2, 0, -1100},   // charge 11.00 %
		{0, 3, 0, 0},           // hold
		{-20000, 2, 0, -10000}, // at most 100 %
	} {
		require.NoError(t, bpc.SetBatteryPower(tc.power))

		assert.Equal(t, []uint16{13, 11, 10, 3}, order(h.take()), "%v W: rates before the mode, grid charging untouched", tc.power)

		s := read()
		assert.Equal(t, tc.mode, s.mode, "%v W mode", tc.power)
		assert.Equal(t, tc.in, s.in, "%v W InWRte", tc.power)
		assert.Equal(t, tc.out, s.out, "%v W OutWRte", tc.power)
		assert.Equal(t, uint16(60), s.rvrt, "revert timeout")
		assert.Equal(t, uint16(1), s.chaGri, "%v W grid charging", tc.power)
	}

	// the charge mode leaves grid charging to its setter, a refresh of the held mode cannot enable it
	bc, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)
	require.NoError(t, gc.SetBatteryGridCharge(false))
	h.take()
	require.NoError(t, bc.SetBatteryMode(api.BatteryCharge))
	assert.NotContains(t, order(h.take()), uint16(15))
	assert.Equal(t, uint16(0), read().chaGri)
	require.NoError(t, gc.SetBatteryGridCharge(true))
	h.take()

	// normal hands back, grid charging is left to its setter
	require.NoError(t, bc.SetBatteryMode(api.BatteryNormal))
	assert.NotContains(t, order(h.take()), uint16(15))
	assert.Equal(t, uint16(0), read().mode)

	require.NoError(t, gc.SetBatteryGridCharge(false))
	assert.Equal(t, uint16(0), read().chaGri)
}

// TestPowerControlNaN guards that with the power setpoint a NaN marker of grid power, battery power and soc reads as
// not available instead of 0, and as 0 without it
func TestPowerControlNaN(t *testing.T) {
	for _, tc := range []struct {
		template string
		usage    string
		regs     map[uint16]uint16
		read     func(api.Meter) error
	}{
		{"huawei-sun2000-hybrid", "grid", map[uint16]uint16{37113: 0x8000}, func(m api.Meter) error {
			_, err := m.CurrentPower()
			return err
		}},
		{"huawei-sun2000-hybrid", "battery", map[uint16]uint16{37765: 0x8000}, func(m api.Meter) error {
			_, err := m.CurrentPower()
			return err
		}},
		{"huawei-sun2000-hybrid", "battery", map[uint16]uint16{37760: 0xffff}, func(m api.Meter) error {
			b, _ := api.Cap[api.Battery](m)
			_, err := b.Soc()
			return err
		}},
		{"solaredge-hybrid", "battery", map[uint16]uint16{0xE174: 0xffff, 0xE175: 0xff7f}, func(m api.Meter) error {
			_, err := m.CurrentPower()
			return err
		}},
		{"solaredge-hybrid", "battery", map[uint16]uint16{0xE184: 0xffff, 0xE185: 0xff7f}, func(m api.Meter) error {
			b, _ := api.Cap[api.Battery](m)
			_, err := b.Soc()
			return err
		}},
	} {
		for _, on := range []bool{true, false} {
			_, port := startRegServer(t, maps.Clone(tc.regs))

			m, err := NewFromConfig(t.Context(), "template", map[string]any{
				"template":            tc.template,
				"usage":               tc.usage,
				"modbus":              "tcpip",
				"host":                "127.0.0.1",
				"port":                port,
				"id":                  1,
				"maxchargepower":      4000,
				"maxdischargepower":   4500,
				"batterypowercontrol": on,
			})
			require.NoError(t, err)

			err = tc.read(m)
			if on {
				assert.ErrorIs(t, err, api.ErrNotAvailable, "%s %s %v", tc.template, tc.usage, tc.regs)
			} else {
				assert.NoError(t, err, "%s %s %v: NaN reads as 0 as before", tc.template, tc.usage, tc.regs)
			}
		}
	}
}

// TestVertoNormalWithoutPowerControl guards that without the power setpoint normal leaves ChaGriSet alone and the
// charge mode writes it
func TestVertoNormalWithoutPowerControl(t *testing.T) {
	h, port, _, base := vertoServer(t)

	m, err := NewFromConfig(t.Context(), "template", map[string]any{
		"template": "fronius-vertoplus",
		"usage":    "battery",
		"modbus":   "tcpip",
		"host":     "127.0.0.1",
		"port":     port,
		"id":       1,
	})
	require.NoError(t, err)

	bc, ok := api.Cap[api.BatteryController](m)
	require.True(t, ok)
	h.take()

	require.NoError(t, bc.SetBatteryMode(api.BatteryNormal))
	assert.NotContains(t, addrs(h.take()), base+15, "ChaGriSet")

	// the charge mode enables grid charging itself, as before
	require.NoError(t, bc.SetBatteryMode(api.BatteryCharge))
	assert.Contains(t, addrs(h.take()), base+15, "ChaGriSet")
}

// TestPowerControlWatchdogWithoutLimits guards that the mode watchdog stays whenever the setpoint is not rendered:
// batterypowercontrol without maxchargepower and maxdischargepower leaves the forced modes to it as before
func TestPowerControlWatchdogWithoutLimits(t *testing.T) {
	for _, template := range []string{"huawei-sun2000-hybrid", "solaredge-hybrid"} {
		for _, tc := range []struct {
			limits   bool
			watchdog bool
		}{
			{false, true},
			{true, false},
		} {
			cfg := map[string]any{
				"template":            template,
				"usage":               "battery",
				"modbus":              "tcpip",
				"host":                "127.0.0.1",
				"port":                502,
				"id":                  1,
				"batterypowercontrol": true,
			}
			if tc.limits {
				cfg["maxchargepower"], cfg["maxdischargepower"] = 4000, 4500
			}

			tmpl, err := templates.ByName(templates.Meter, template)
			require.NoError(t, err)
			b, _, err := tmpl.RenderResult(templates.Meter, templates.RenderModeInstance, cfg)
			require.NoError(t, err)

			var instance struct {
				Other map[string]any `yaml:",inline"`
			}
			require.NoError(t, yaml.Unmarshal(b, &instance))

			assert.Equal(t, tc.watchdog, strings.Contains(string(b), "source: watchdog"), "%s limits %v", template, tc.limits)
			_, setpoint := instance.Other["batterypower"]
			assert.Equal(t, tc.limits, setpoint, "%s limits %v", template, tc.limits)
		}
	}
}
