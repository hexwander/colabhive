package desktop

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestEncodeColabHiveICOAndWindowsSyso(t *testing.T) {
	ico, err := EncodeColabHiveICO()
	if err != nil {
		t.Fatalf("EncodeColabHiveICO: %v", err)
	}
	if len(ico) < 10000 {
		t.Fatalf("ICO unexpectedly small: %d bytes", len(ico))
	}
	// Verify ICONDIR header: reserved=0, type=1, count=7.
	if binary.LittleEndian.Uint16(ico[0:2]) != 0 || binary.LittleEndian.Uint16(ico[2:4]) != 1 ||
		int(binary.LittleEndian.Uint16(ico[4:6])) != len(standardWindowsIconSizes) {
		t.Fatalf("invalid ICO header: %x", ico[:6])
	}

	for _, tc := range []struct {
		arch    string
		machine uint16
		reloc   uint16
	}{
		{"amd64", coffMachineAMD64, coffRelocAMD64Addr32NB},
		{"arm64", coffMachineARM64, coffRelocARM64Addr32NB},
	} {
		syso, err := EncodeColabHiveWindowsSyso(tc.arch)
		if err != nil {
			t.Fatalf("EncodeColabHiveWindowsSyso(%s): %v", tc.arch, err)
		}
		if len(syso) < 10000 {
			t.Fatalf("%s syso unexpectedly small: %d bytes", tc.arch, len(syso))
		}
		if got := binary.LittleEndian.Uint16(syso[0:2]); got != tc.machine {
			t.Fatalf("%s machine mismatch: got 0x%x want 0x%x", tc.arch, got, tc.machine)
		}
		if string(syso[20:25]) != ".rsrc" {
			t.Fatalf("%s missing .rsrc section header", tc.arch)
		}
		if !bytes.Contains(syso, []byte("PerMonitorV2")) {
			t.Fatalf("%s syso missing DPI manifest", tc.arch)
		}
		// Verify relocation type in first relocation entry matches architecture.
		relocPtr := binary.LittleEndian.Uint32(syso[44:48])
		gotRelocType := binary.LittleEndian.Uint16(syso[relocPtr+8 : relocPtr+10])
		if gotRelocType != tc.reloc {
			t.Fatalf("%s reloc type mismatch: got 0x%x want 0x%x", tc.arch, gotRelocType, tc.reloc)
		}
	}

	tmpDir := t.TempDir()
	if err := WriteColabHiveWindowsSysoFiles(tmpDir); err != nil {
		t.Fatalf("WriteColabHiveWindowsSysoFiles: %v", err)
	}
	for _, name := range []string{"rsrc_windows_amd64.syso", "rsrc_windows_arm64.syso"} {
		st, err := os.Stat(filepath.Join(tmpDir, name))
		if err != nil || st.Size() < 10000 {
			t.Fatalf("expected written %s, err=%v", name, err)
		}
	}
}
