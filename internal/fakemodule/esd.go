package fakemodule

// ESD self-check: CMD 0x8030 on 0.8 and 0x8040 on 1.0 (on 1.0, 0x8030 is the
// remote end's Get FW Info). The reply is the overall status (0x01 pass, 0x00
// fail), then one result code for each of the eight host lanes and each of the
// eight media lanes. A 1.0 module also maps each lane to its DSP slice and lane
// on page 0xEA (host lanes at 136, media lanes at 152), which the collector
// reads before the command.

const (
	cmdESDV1    = 0x8030
	cmdESDV2    = 0x8040
	esdLanePage = 0xEA

	esdLaneSuccess     = 0x01
	esdLaneVSS         = 0x04
	esdLaneInputSignal = 0x10
)

// esdReply answers an ESD self-check as hardware does on a working link: the
// check restarts the link, so every host lane reports an input-signal error
// and the status a fail (0x00), while every media lane reports success. With
// ESDFail, host lane 2 reports a VSS error and media lane 5 an input-signal
// error.
func (m *Module) esdReply() []byte {
	m.ESDCount++
	rlp := make([]byte, 17)
	for i := 1; i <= 8; i++ {
		rlp[i] = esdLaneInputSignal
	}
	for i := 9; i < len(rlp); i++ {
		rlp[i] = esdLaneSuccess
	}
	if m.ESDFail {
		rlp[1+2] = esdLaneVSS
		rlp[9+5] = esdLaneInputSignal
	}
	return rlp
}

// SetESDLaneMap writes a 1.0 module's ESD lane map on page 0xEA: host lane i on
// DSP slice 0 lane i, media lane i on slice 1 lane i (slice in the top 3 bits,
// lane in the low 5).
func (m *Module) SetESDLaneMap() {
	p := m.upper(esdLanePage)
	for i := 0; i < 8; i++ {
		p[136-128+i] = byte(i)
		p[152-128+i] = 1<<5 | byte(i)
	}
}
