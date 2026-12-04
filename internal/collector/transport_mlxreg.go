// Cumulus mlxreg transport: MCIA register access via the mstflint `mlxreg` CLI,
// one process per op. Page selection is carried per op, so no byte-127 write
// is ever issued. Used when the sx_core sysfs tree is absent; see
// transport_sysfs.go for the preferred Cumulus path.
package collector

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	mciaI2CAddr = 0x50
	mciaReg     = "MCIA"
)

// mlxregTransport does MCIA access via the mstflint `mlxreg` CLI, one process
// per op; how many run at once is bounded by the collector's op slots
// (-concurrency). It must run as root or as a user permitted to invoke
// `mlxreg` without a password.
type mlxregTransport struct {
	bin       string // mlxreg binary (or a compatible simulator)
	mstDev    string
	i2cAddr   int
	chunk     int
	slotIndex int
	opTimeout time.Duration
}

func (t *mlxregTransport) indexes(module, page, offset, size int) string {
	// `l` (MCIA lock bit) is deliberately omitted: it is not an INDEX field in
	// newer MFT register DBs (mlxreg rejects it) and defaults to 0 for reads.
	return fmt.Sprintf(
		"slot_index=%d,module=%d,i2c_device_address=%d,page_number=%d,device_address=%d,size=%d",
		t.slotIndex, module, t.i2cAddr, page, offset, size,
	)
}

func (t *mlxregTransport) run(ctx context.Context, args []string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	cctx, cancel := context.WithTimeout(ctx, t.opTimeout)
	defer cancel()

	base := append([]string{"-d", t.mstDev, "--reg_name", mciaReg, "-y"}, args...)
	bin := t.bin
	if bin == "" {
		bin = "mlxreg"
	}
	cmd := exec.CommandContext(cctx, bin, base...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	runErr := cmd.Run()
	op, idx := "get", ""
	for i, a := range args {
		if a == "--set" {
			op = "set"
		}
		if a == "--indexes" && i+1 < len(args) {
			idx = args[i+1]
		}
	}
	slog.Default().Debug("mlxreg op", "op", op, "idx", idx,
		"dur", time.Since(start).Round(time.Millisecond), "err", runErr != nil)
	if err := runErr; err != nil {
		if cctx.Err() == context.DeadlineExceeded {
			return "", &transportError{"mlxreg timed out"}
		}
		return "", &transportError{fmt.Sprintf("mlxreg: %v: %s", err, strings.TrimSpace(stderr.String()))}
	}
	return stdout.String(), nil
}

func (t *mlxregTransport) read(ctx context.Context, module, page, offset, length int) ([]byte, error) {
	var result []byte
	for length > 0 {
		n := min(length, t.chunk)
		text, err := t.run(ctx, []string{"--indexes", t.indexes(module, page, offset, n), "--get"})
		if err != nil {
			return nil, err
		}
		result = append(result, bytesFromDwords(parseDwords(text), n)...)
		offset += n
		length -= n
	}
	return result, nil
}

func (t *mlxregTransport) write(ctx context.Context, module, page, offset int, data []byte) error {
	for i := 0; i < len(data); i += t.chunk {
		chunk := data[i:min(i+t.chunk, len(data))]
		var sets []string
		for d := 0; d < len(chunk); d += 4 {
			var w [4]byte
			copy(w[:], chunk[d:min(d+4, len(chunk))])
			dw := uint32(w[0])<<24 | uint32(w[1])<<16 | uint32(w[2])<<8 | uint32(w[3])
			sets = append(sets, fmt.Sprintf("dword[%d]=0x%08x", d/4, dw))
		}
		if _, err := t.run(ctx, []string{
			"--indexes", t.indexes(module, page, offset+i, len(chunk)),
			"--set", strings.Join(sets, ","),
		}); err != nil {
			return err
		}
	}
	return nil
}

var dwordRE = regexp.MustCompile(`dword[_\[]?(\d+)\]?\s*[|=:]\s*0x([0-9a-fA-F]+)`)

func parseDwords(text string) map[int]uint32 {
	m := make(map[int]uint32)
	for _, sub := range dwordRE.FindAllStringSubmatch(text, -1) {
		idx, _ := strconv.Atoi(sub[1])
		v, _ := strconv.ParseUint(sub[2], 16, 64)
		m[idx] = uint32(v)
	}
	return m
}

// bytesFromDwords flattens MCIA dwords big-endian: byte at addr+0 is the MSB of dword0.
func bytesFromDwords(dwords map[int]uint32, count int) []byte {
	out := make([]byte, 0, ((count+3)/4)*4)
	for i := 0; i < (count+3)/4; i++ {
		dw := dwords[i]
		out = append(out, byte(dw>>24), byte(dw>>16), byte(dw>>8), byte(dw))
	}
	return out[:count]
}
