package desktop

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	winResourceTypeIcon      uint32 = 3
	winResourceTypeGroupIcon uint32 = 14
	winResourceTypeManifest  uint32 = 24
	winLangENUS              uint32 = 0x0409

	coffMachineAMD64 uint16 = 0x8664
	coffMachineARM64 uint16 = 0xAA64

	coffRelocAMD64Addr32NB uint16 = 0x0003
	coffRelocARM64Addr32NB uint16 = 0x0002

	coffScnCntInitializedData uint32 = 0x00000040
	coffScnMemRead            uint32 = 0x40000000
)

var standardWindowsIconSizes = []int{16, 24, 32, 48, 64, 128, 256}

const defaultWindowsAppManifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity version="1.0.0.0" processorArchitecture="*" name="ColabHive.Desktop" type="win32"/>
  <description>ColabHive GPU Control Plane &amp; Desktop App</description>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3">
    <security>
      <requestedPrivileges>
        <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
      </requestedPrivileges>
    </security>
  </trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application>
      <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
      <supportedOS Id="{1f676c76-80e1-4239-95bb-83d0f6d0da78}"/>
      <supportedOS Id="{4a2f28e3-53b9-4441-ba9c-d69d4a4a6e38}"/>
      <supportedOS Id="{35138b9a-5d96-4fbd-8e2d-a2440225f93a}"/>
    </application>
  </compatibility>
  <application xmlns="urn:schemas-microsoft-com:asm.v3">
    <windowsSettings>
      <dpiAware xmlns="http://schemas.microsoft.com/SMI/2005/WindowsSettings">true/pm</dpiAware>
      <dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2, PerMonitor</dpiAwareness>
    </windowsSettings>
  </application>
  <dependency>
    <dependentAssembly>
      <assemblyIdentity type="win32" name="Microsoft.Windows.Common-Controls" version="6.0.0.0" processorArchitecture="*" publicKeyToken="6595b64144ccf1df" language="*"/>
    </dependentAssembly>
  </dependency>
</assembly>
`

type winIconImage struct {
	size int
	data []byte
}

// encodeWin32IconDIB renders a 32-bit BGRA bottom-up DIB (BITMAPINFOHEADER + XOR + 1bpp AND mask)
// suitable for RT_ICON / ICO payloads at sizes <= 48px for universal Win32 shell compatibility.
func encodeWin32IconDIB(size int) []byte {
	bgraTopDown := RenderColabHiveIconBGRA(size)
	rowBytes := size * 4
	andStride := ((size + 31) / 32) * 4

	xorBuf := make([]byte, rowBytes*size)
	andBuf := make([]byte, andStride*size)

	for y := 0; y < size; y++ {
		srcY := size - 1 - y // Bottom-up scanline order for positive biHeight
		copy(xorBuf[y*rowBytes:(y+1)*rowBytes], bgraTopDown[srcY*rowBytes:(srcY+1)*rowBytes])
		andRowOff := y * andStride
		for x := 0; x < size; x++ {
			alpha := bgraTopDown[(srcY*size+x)*4+3]
			if alpha == 0 {
				andBuf[andRowOff+(x>>3)] |= 1 << uint(7-(x&7))
			}
		}
	}

	var buf bytes.Buffer
	buf.Grow(40 + len(xorBuf) + len(andBuf))
	// BITMAPINFOHEADER (40 bytes)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(40))                    // biSize
	_ = binary.Write(&buf, binary.LittleEndian, int32(size))                   // biWidth
	_ = binary.Write(&buf, binary.LittleEndian, int32(size*2))                 // biHeight (XOR + AND)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))                     // biPlanes
	_ = binary.Write(&buf, binary.LittleEndian, uint16(32))                    // biBitCount
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))                     // biCompression = BI_RGB
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(xorBuf)+len(andBuf))) // biSizeImage
	_ = binary.Write(&buf, binary.LittleEndian, int32(0))                      // biXPelsPerMeter
	_ = binary.Write(&buf, binary.LittleEndian, int32(0))                      // biYPelsPerMeter
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))                     // biClrUsed
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))                     // biClrImportant
	buf.Write(xorBuf)
	buf.Write(andBuf)
	return buf.Bytes()
}

func buildStandardWindowsIconImages() ([]winIconImage, error) {
	images := make([]winIconImage, 0, len(standardWindowsIconSizes))
	for _, size := range standardWindowsIconSizes {
		var payload []byte
		if size <= 48 {
			payload = encodeWin32IconDIB(size)
		} else {
			var err error
			payload, err = EncodeColabHivePNG(size)
			if err != nil {
				return nil, fmt.Errorf("encode %dpx PNG icon: %w", size, err)
			}
		}
		images = append(images, winIconImage{size: size, data: payload})
	}
	return images, nil
}

// EncodeColabHiveICO builds a standard multi-resolution Windows `.ico` file
// (16, 24, 32, 48px 32-bit DIB + 64, 128, 256px PNG) in 100% pure Go.
func EncodeColabHiveICO() ([]byte, error) {
	images, err := buildStandardWindowsIconImages()
	if err != nil {
		return nil, err
	}
	headerLen := 6 + 16*len(images)
	var out bytes.Buffer
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))           // idReserved
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))           // idType = ICO
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(images))) // idCount

	offset := uint32(headerLen)
	for _, img := range images {
		dim := byte(img.size)
		if img.size >= 256 {
			dim = 0
		}
		out.WriteByte(dim)                                           // bWidth
		out.WriteByte(dim)                                           // bHeight
		out.WriteByte(0)                                             // bColorCount
		out.WriteByte(0)                                             // bReserved
		_ = binary.Write(&out, binary.LittleEndian, uint16(1))       // wPlanes
		_ = binary.Write(&out, binary.LittleEndian, uint16(32))      // wBitCount
		_ = binary.Write(&out, binary.LittleEndian, uint32(len(img.data))) // dwBytesInRes
		_ = binary.Write(&out, binary.LittleEndian, offset)          // dwImageOffset
		offset += uint32(len(img.data))
	}
	for _, img := range images {
		out.Write(img.data)
	}
	return out.Bytes(), nil
}

func encodeGroupIconResource(images []winIconImage) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))           // idReserved
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))           // idType = ICO
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(images))) // idCount
	for idx, img := range images {
		dim := byte(img.size)
		if img.size >= 256 {
			dim = 0
		}
		buf.WriteByte(dim)                                                 // bWidth
		buf.WriteByte(dim)                                                 // bHeight
		buf.WriteByte(0)                                                   // bColorCount
		buf.WriteByte(0)                                                   // bReserved
		_ = binary.Write(&buf, binary.LittleEndian, uint16(1))             // wPlanes
		_ = binary.Write(&buf, binary.LittleEndian, uint16(32))            // wBitCount
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(img.data))) // dwBytesInRes
		_ = binary.Write(&buf, binary.LittleEndian, uint16(idx+1))         // nID (matches RT_ICON ID)
	}
	return buf.Bytes()
}

type rsrcLeaf struct {
	resType uint32
	resID   uint32
	langID  uint32
	data    []byte
}

// EncodeColabHiveWindowsSyso generates a linkable Windows COFF `.rsrc` resource object (`.syso`)
// embedding the multi-resolution ColabHive app icon and PerMonitorV2 DPI manifest for the given
// target architecture ("amd64" or "arm64"). Pure Go — no windres/rsrc external tools required.
func EncodeColabHiveWindowsSyso(goarch string) ([]byte, error) {
	var machine uint16
	var relocType uint16
	switch strings.ToLower(strings.TrimSpace(goarch)) {
	case "amd64", "x86_64":
		machine = coffMachineAMD64
		relocType = coffRelocAMD64Addr32NB
	case "arm64", "aarch64":
		machine = coffMachineARM64
		relocType = coffRelocARM64Addr32NB
	default:
		return nil, fmt.Errorf("unsupported Windows architecture %q (want amd64 or arm64)", goarch)
	}

	images, err := buildStandardWindowsIconImages()
	if err != nil {
		return nil, err
	}
	leaves := make([]rsrcLeaf, 0, len(images)+2)
	for i, img := range images {
		leaves = append(leaves, rsrcLeaf{
			resType: winResourceTypeIcon,
			resID:   uint32(i + 1),
			langID:  winLangENUS,
			data:    img.data,
		})
	}
	leaves = append(leaves, rsrcLeaf{
		resType: winResourceTypeGroupIcon,
		resID:   1,
		langID:  winLangENUS,
		data:    encodeGroupIconResource(images),
	})
	leaves = append(leaves, rsrcLeaf{
		resType: winResourceTypeManifest,
		resID:   1,
		langID:  winLangENUS,
		data:    []byte(defaultWindowsAppManifest),
	})

	rsrcBytes, relocOffsets := buildRsrcSection(leaves)
	return wrapRsrcCOFF(machine, relocType, rsrcBytes, relocOffsets), nil
}

// WriteColabHiveWindowsSysoFiles writes both `rsrc_windows_amd64.syso` and
// `rsrc_windows_arm64.syso` into dir so `go build` automatically embeds the ColabHive
// application icon and manifest into Windows binaries on any host OS.
func WriteColabHiveWindowsSysoFiles(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("target directory is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, arch := range []string{"amd64", "arm64"} {
		data, err := EncodeColabHiveWindowsSyso(arch)
		if err != nil {
			return fmt.Errorf("encode %s syso: %w", arch, err)
		}
		target := filepath.Join(dir, fmt.Sprintf("rsrc_windows_%s.syso", arch))
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", target, err)
		}
	}
	return nil
}

func buildRsrcSection(leaves []rsrcLeaf) ([]byte, []uint32) {
	// Group leaves into sorted Type -> ID -> Lang hierarchy (PE spec requires ascending integer IDs).
	typeMap := map[uint32]map[uint32][]rsrcLeaf{}
	for _, lf := range leaves {
		if typeMap[lf.resType] == nil {
			typeMap[lf.resType] = map[uint32][]rsrcLeaf{}
		}
		typeMap[lf.resType][lf.resID] = append(typeMap[lf.resType][lf.resID], lf)
	}
	typeIDs := make([]uint32, 0, len(typeMap))
	for t := range typeMap {
		typeIDs = append(typeIDs, t)
	}
	sort.Slice(typeIDs, func(i, j int) bool { return typeIDs[i] < typeIDs[j] })

	type idGroup struct {
		id     uint32
		leaves []rsrcLeaf
	}
	type typeGroup struct {
		resType uint32
		ids     []idGroup
	}
	groups := make([]typeGroup, 0, len(typeIDs))
	totalIDDirs := 0
	totalLeaves := 0
	for _, t := range typeIDs {
		ids := make([]uint32, 0, len(typeMap[t]))
		for id := range typeMap[t] {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		tg := typeGroup{resType: t}
		for _, id := range ids {
			lfs := typeMap[t][id]
			sort.Slice(lfs, func(i, j int) bool { return lfs[i].langID < lfs[j].langID })
			tg.ids = append(tg.ids, idGroup{id: id, leaves: lfs})
			totalIDDirs++
			totalLeaves += len(lfs)
		}
		groups = append(groups, tg)
	}

	// Pass 1: compute exact offsets for Level 1 (root), Level 2 (types), Level 3 (langs),
	// IMAGE_RESOURCE_DATA_ENTRY table, and 8-byte aligned raw payloads.
	const dirHeaderSize = 16
	const dirEntrySize = 8
	const dataEntrySize = 16

	offset := uint32(0)
	// Level 1: root directory
	offset += uint32(dirHeaderSize + len(groups)*dirEntrySize)

	// Level 2: one directory per resource type
	typeDirOffsets := make([]uint32, len(groups))
	for i, tg := range groups {
		typeDirOffsets[i] = offset
		offset += uint32(dirHeaderSize + len(tg.ids)*dirEntrySize)
	}

	// Level 3: one directory per (type, id)
	langDirOffsets := make([][]uint32, len(groups))
	for i, tg := range groups {
		langDirOffsets[i] = make([]uint32, len(tg.ids))
		for j, ig := range tg.ids {
			langDirOffsets[i][j] = offset
			offset += uint32(dirHeaderSize + len(ig.leaves)*dirEntrySize)
		}
	}

	// Data entries table
	dataEntryStart := offset
	offset += uint32(totalLeaves * dataEntrySize)
	// Align payload region to 8 bytes
	if rem := offset % 8; rem != 0 {
		offset += 8 - rem
	}

	// Compute payload offsets
	payloadOffsets := make([]uint32, 0, totalLeaves)
	for _, tg := range groups {
		for _, ig := range tg.ids {
			for _, lf := range ig.leaves {
				payloadOffsets = append(payloadOffsets, offset)
				offset += uint32(len(lf.data))
				if rem := offset % 8; rem != 0 {
					offset += 8 - rem
				}
			}
		}
	}
	// Pad section length to 4 bytes
	if rem := offset % 4; rem != 0 {
		offset += 4 - rem
	}

	// Pass 2: serialize `.rsrc` bytes
	var buf bytes.Buffer
	buf.Grow(int(offset))
	writeDirHeader := func(numIDEntries int) {
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0))            // Characteristics
		_ = binary.Write(&buf, binary.LittleEndian, uint32(0))            // TimeDateStamp
		_ = binary.Write(&buf, binary.LittleEndian, uint16(0))            // MajorVersion
		_ = binary.Write(&buf, binary.LittleEndian, uint16(0))            // MinorVersion
		_ = binary.Write(&buf, binary.LittleEndian, uint16(0))            // NumberOfNamedEntries
		_ = binary.Write(&buf, binary.LittleEndian, uint16(numIDEntries)) // NumberOfIdEntries
	}
	writeDirEntry := func(id, off uint32, isSubDir bool) {
		_ = binary.Write(&buf, binary.LittleEndian, id)
		if isSubDir {
			off |= 0x80000000
		}
		_ = binary.Write(&buf, binary.LittleEndian, off)
	}

	// Level 1: root
	writeDirHeader(len(groups))
	for i, tg := range groups {
		writeDirEntry(tg.resType, typeDirOffsets[i], true)
	}

	// Level 2: types
	for i, tg := range groups {
		writeDirHeader(len(tg.ids))
		for j, ig := range tg.ids {
			writeDirEntry(ig.id, langDirOffsets[i][j], true)
		}
	}

	// Level 3: languages
	leafIdx := 0
	for _, tg := range groups {
		for _, ig := range tg.ids {
			writeDirHeader(len(ig.leaves))
			for _, lf := range ig.leaves {
				deOff := dataEntryStart + uint32(leafIdx*dataEntrySize)
				writeDirEntry(lf.langID, deOff, false)
				leafIdx++
			}
		}
	}

	// IMAGE_RESOURCE_DATA_ENTRY table + collect ADDR32NB relocation offsets
	relocOffsets := make([]uint32, 0, totalLeaves)
	leafIdx = 0
	for _, tg := range groups {
		for _, ig := range tg.ids {
			for _, lf := range ig.leaves {
				relocOffsets = append(relocOffsets, uint32(buf.Len()))
				_ = binary.Write(&buf, binary.LittleEndian, payloadOffsets[leafIdx]) // OffsetToData (relocated to RVA)
				_ = binary.Write(&buf, binary.LittleEndian, uint32(len(lf.data)))    // Size
				_ = binary.Write(&buf, binary.LittleEndian, uint32(0))               // CodePage
				_ = binary.Write(&buf, binary.LittleEndian, uint32(0))               // Reserved
				leafIdx++
			}
		}
	}

	// Pad to payload start & write payloads
	for buf.Len() < int(payloadOffsets[0]) {
		buf.WriteByte(0)
	}
	leafIdx = 0
	for _, tg := range groups {
		for _, ig := range tg.ids {
			for _, lf := range ig.leaves {
				for buf.Len() < int(payloadOffsets[leafIdx]) {
					buf.WriteByte(0)
				}
				buf.Write(lf.data)
				leafIdx++
			}
		}
	}
	for buf.Len() < int(offset) {
		buf.WriteByte(0)
	}
	return buf.Bytes(), relocOffsets
}

func wrapRsrcCOFF(machine uint16, relocType uint16, rsrcBytes []byte, relocOffsets []uint32) []byte {
	const (
		coffHeaderSize    = 20
		sectionHeaderSize = 40
		relocEntrySize    = 10
		symbolEntrySize   = 18
	)
	rawDataPtr := uint32(coffHeaderSize + sectionHeaderSize)
	relocPtr := rawDataPtr + uint32(len(rsrcBytes))
	symTablePtr := relocPtr + uint32(len(relocOffsets)*relocEntrySize)

	var out bytes.Buffer
	out.Grow(int(symTablePtr) + symbolEntrySize + 4)

	// 1. COFF File Header (20 bytes)
	_ = binary.Write(&out, binary.LittleEndian, machine)     // Machine
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))   // NumberOfSections
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))   // TimeDateStamp
	_ = binary.Write(&out, binary.LittleEndian, symTablePtr) // PointerToSymbolTable
	_ = binary.Write(&out, binary.LittleEndian, uint32(1))   // NumberOfSymbols
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))   // SizeOfOptionalHeader
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))   // Characteristics

	// 2. Section Header `.rsrc` (40 bytes)
	var name [8]byte
	copy(name[:], ".rsrc")
	out.Write(name[:])
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))                  // VirtualSize
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))                  // VirtualAddress
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(rsrcBytes)))     // SizeOfRawData
	_ = binary.Write(&out, binary.LittleEndian, rawDataPtr)                 // PointerToRawData
	_ = binary.Write(&out, binary.LittleEndian, relocPtr)                   // PointerToRelocations
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))                  // PointerToLinenumbers
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(relocOffsets)))  // NumberOfRelocations
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))                  // NumberOfLinenumbers
	_ = binary.Write(&out, binary.LittleEndian, coffScnCntInitializedData|coffScnMemRead)

	// 3. Raw `.rsrc` section data
	out.Write(rsrcBytes)

	// 4. Relocations (10 bytes each)
	for _, rOff := range relocOffsets {
		_ = binary.Write(&out, binary.LittleEndian, rOff)      // VirtualAddress
		_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // SymbolTableIndex (.rsrc)
		_ = binary.Write(&out, binary.LittleEndian, relocType) // Type (ADDR32NB)
	}

	// 5. Symbol Table (1 symbol: `.rsrc` static section symbol, 18 bytes)
	out.Write(name[:])
	_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // Value
	_ = binary.Write(&out, binary.LittleEndian, int16(1))  // SectionNumber (1-based)
	_ = binary.Write(&out, binary.LittleEndian, uint16(0)) // Type
	out.WriteByte(3)                                       // StorageClass = IMAGE_SYM_CLASS_STATIC
	out.WriteByte(0)                                       // NumberOfAuxSymbols

	// 6. String Table (4 bytes, empty)
	_ = binary.Write(&out, binary.LittleEndian, uint32(4))

	return out.Bytes()
}
