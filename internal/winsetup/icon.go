package winsetup

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
)

// RenderAppIconImage renders the Agent-Bot multi-AI gateway emblem at size x size
// with 4x4 supersampled anti-aliasing and a clean alpha-transparent border.
func RenderAppIconImage(size int) *image.NRGBA {
	if size < 16 {
		size = 16
	}
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	const samples = 4
	invN := 1.0 / float64(samples)
	invTotal := 1.0 / float64(samples*samples)
	fSize := float64(size)

	for py := 0; py < size; py++ {
		for px := 0; px < size; px++ {
			var rSum, gSum, bSum, aSum float64
			for sy := 0; sy < samples; sy++ {
				for sx := 0; sx < samples; sx++ {
					// Normalized coordinates u, v in [0, 1]
					u := (float64(px) + (float64(sx)+0.5)*invN) / fSize
					v := (float64(py) + (float64(sy)+0.5)*invN) / fSize
					cr, cg, cb, ca := sampleEmblem(u, v)
					// Premultiply during supersample accumulation to avoid dark fringes
					rSum += cr * ca
					gSum += cg * ca
					bSum += cb * ca
					aSum += ca
				}
			}
			aAvg := aSum * invTotal
			if aAvg <= 0.001 {
				continue
			}
			rAvg := (rSum * invTotal) / aAvg
			gAvg := (gSum * invTotal) / aAvg
			bAvg := (bSum * invTotal) / aAvg
			img.SetNRGBA(px, py, color.NRGBA{
				R: clampByte(rAvg),
				G: clampByte(gAvg),
				B: clampByte(bAvg),
				A: clampByte(aAvg),
			})
		}
	}
	return img
}

// sampleEmblem evaluates the normalized [0,1]x[0,1] vector SDF scene.
func sampleEmblem(u, v float64) (r, g, b, a float64) {
	// 1. Rounded-square app badge base: center (0.5, 0.5), half-size 0.44, corner radius 0.21
	dBase := sdRoundedBox(u-0.5, v-0.5, 0.44, 0.44, 0.21)
	if dBase > 0 {
		return 0, 0, 0, 0
	}

	// Diagonal royal-blue -> indigo gradient
	t := clamp01((u*0.55 + v*0.75) / 1.3)
	// Top-left: #38BDF8 / #2563EB -> Bottom-right: #4338CA / #1E1B4B
	r = lerp(0.16, 0.26, t)
	g = lerp(0.47, 0.21, t)
	b = lerp(0.96, 0.82, t)

	// Subtle top-left glow highlight
	glow := math.Exp(-((u-0.26)*(u-0.26) + (v-0.20)*(v-0.20)) * 5.5)
	r = clamp01(r + 0.14*glow)
	g = clamp01(g + 0.22*glow)
	b = clamp01(b + 0.08*glow)

	// Subtle inner border rim highlight near dBase == 0
	if dBase > -0.022 {
		rim := (1.0 - (-dBase / 0.022)) * 0.16
		r = clamp01(r + rim)
		g = clamp01(g + rim)
		b = clamp01(b + rim)
	}

	// 2. Soft drop shadow beneath robot head
	dShadow := sdRoundedBox(u-0.5, v-0.565, 0.255, 0.205, 0.105)
	if dShadow < 0 {
		r *= 0.80
		g *= 0.80
		b *= 0.84
	}

	// 3. Antenna stem + glowing signal orb at top
	dStem := sdRoundedBox(u-0.5, v-0.27, 0.024, 0.065, 0.012)
	if dStem < 0 {
		r, g, b = 0.88, 0.94, 1.0
	}
	dOrb := math.Hypot(u-0.5, v-0.185) - 0.052
	if dOrb < 0 {
		orbGlow := clamp01(1.0 - math.Hypot(u-0.485, v-0.172)/0.07)
		r = lerp(0.22, 0.72, orbGlow)
		g = lerp(0.82, 0.97, orbGlow)
		b = 1.0
	}

	// 4. Side ear pods
	dEars := sdRoundedBox(u-0.5, v-0.54, 0.315, 0.075, 0.038)
	if dEars < 0 {
		r, g, b = 0.78, 0.88, 0.99
	}

	// 5. Robot helmet shell (white with soft vertical shading)
	dHead := sdRoundedBox(u-0.5, v-0.54, 0.258, 0.205, 0.105)
	if dHead < 0 {
		shade := clamp01((v - 0.34) / 0.42)
		r = lerp(1.00, 0.90, shade)
		g = lerp(1.00, 0.94, shade)
		b = lerp(1.00, 0.99, shade)
	}

	// 6. Dark visor screen inside helmet
	dVisor := sdRoundedBox(u-0.5, v-0.535, 0.192, 0.118, 0.062)
	if dVisor < 0 {
		vShade := clamp01((v - 0.42) / 0.24)
		r = lerp(0.06, 0.10, vShade)
		g = lerp(0.09, 0.15, vShade)
		b = lerp(0.18, 0.27, vShade)

		// 7. Luminous cyan eyes + specular sparkle
		dLeftEye := math.Hypot(u-0.412, v-0.525) - 0.043
		dRightEye := math.Hypot(u-0.588, v-0.525) - 0.043
		if dLeftEye < 0 || dRightEye < 0 {
			r, g, b = 0.22, 0.85, 0.98
			if math.Hypot(u-0.398, v-0.510) < 0.015 || math.Hypot(u-0.574, v-0.510) < 0.015 {
				r, g, b = 0.92, 0.99, 1.0
			}
		}

		// Subtle cyan status bar smile below eyes
		dSmile := sdRoundedBox(u-0.5, v-0.605, 0.052, 0.013, 0.0065)
		if dSmile < 0 {
			r, g, b = 0.22, 0.78, 0.95
		}
	}

	return r, g, b, 1.0
}

func sdRoundedBox(px, py, bx, by, rad float64) float64 {
	qx := math.Abs(px) - bx + rad
	qy := math.Abs(py) - by + rad
	outDist := math.Hypot(math.Max(qx, 0), math.Max(qy, 0))
	inDist := math.Min(math.Max(qx, qy), 0)
	return outDist + inDist - rad
}

func lerp(a, b, t float64) float64 {
	return a + (b-a)*t
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func clampByte(v float64) uint8 {
	n := int(math.Round(clamp01(v) * 255.0))
	if n < 0 {
		return 0
	}
	if n > 255 {
		return 255
	}
	return uint8(n)
}

// RenderAppIconPNG encodes the Agent-Bot icon as a PNG at the requested pixel dimension.
func RenderAppIconPNG(size int) ([]byte, error) {
	img := RenderAppIconImage(size)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type iconPayload struct {
	size int
	data []byte
}

func buildIconPayloads() ([]iconPayload, error) {
	// Use 32-bit BGRA DIB for 16/32/48 (maximum legacy & Shell compatibility) and PNG for 256.
	sizes := []int{16, 32, 48, 256}
	out := make([]iconPayload, 0, len(sizes))
	for _, sz := range sizes {
		img := RenderAppIconImage(sz)
		var raw []byte
		if sz >= 256 {
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				return nil, err
			}
			raw = buf.Bytes()
		} else {
			raw = encodeIconDIB32(img)
		}
		out = append(out, iconPayload{size: sz, data: raw})
	}
	return out, nil
}

// encodeIconDIB32 encodes an NRGBA image into a Windows ICO/RT_ICON 32-bit BGRA DIB
// (BITMAPINFOHEADER with doubled biHeight + bottom-up BGRA pixels + 1-bit AND mask).
func encodeIconDIB32(img *image.NRGBA) []byte {
	w := img.Bounds().Dx()
	h := img.Bounds().Dy()
	andRowBytes := ((w + 31) / 32) * 4
	xorSize := w * h * 4
	andSize := andRowBytes * h

	var buf bytes.Buffer
	buf.Grow(40 + xorSize + andSize)

	// BITMAPINFOHEADER (40 bytes)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(40))              // biSize
	_ = binary.Write(&buf, binary.LittleEndian, int32(w))                // biWidth
	_ = binary.Write(&buf, binary.LittleEndian, int32(h*2))              // biHeight (XOR + AND)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))               // biPlanes
	_ = binary.Write(&buf, binary.LittleEndian, uint16(32))              // biBitCount
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))               // biCompression (BI_RGB)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(xorSize+andSize)) // biSizeImage
	_ = binary.Write(&buf, binary.LittleEndian, int32(0))                // biXPelsPerMeter
	_ = binary.Write(&buf, binary.LittleEndian, int32(0))                // biYPelsPerMeter
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))               // biClrUsed
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))               // biClrImportant

	// Bottom-up 32-bit BGRA XOR mask
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			c := img.NRGBAAt(x, y)
			buf.WriteByte(c.B)
			buf.WriteByte(c.G)
			buf.WriteByte(c.R)
			buf.WriteByte(c.A)
		}
	}

	// Bottom-up 1-bit AND mask (bit=1 where alpha == 0)
	row := make([]byte, andRowBytes)
	for y := h - 1; y >= 0; y-- {
		for i := range row {
			row[i] = 0
		}
		for x := 0; x < w; x++ {
			if img.NRGBAAt(x, y).A == 0 {
				row[x/8] |= 0x80 >> uint(x%8)
			}
		}
		buf.Write(row)
	}
	return buf.Bytes()
}

// BuildAppICO generates a multi-resolution Windows .ico file (16, 32, 48, 256).
func BuildAppICO() ([]byte, error) {
	items, err := buildIconPayloads()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(items)))

	offset := uint32(6 + len(items)*16)
	for _, it := range items {
		dim := uint8(it.size)
		if it.size >= 256 {
			dim = 0
		}
		buf.WriteByte(dim)
		buf.WriteByte(dim)
		buf.WriteByte(0)
		buf.WriteByte(0)
		_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(32))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(it.data)))
		_ = binary.Write(&buf, binary.LittleEndian, offset)
		offset += uint32(len(it.data))
	}
	for _, it := range items {
		buf.Write(it.data)
	}
	return buf.Bytes(), nil
}

// BuildWindowsResourceSyso builds a PE/COFF `.syso` object file containing `.rsrc`
// RT_ICON and RT_GROUP_ICON resources so `go build` embeds the Windows .exe icon natively
// without requiring external tools (`windres` / `rsrc`) or CGO.
func BuildWindowsResourceSyso(goarch string) ([]byte, error) {
	var machine, relocType uint16
	switch goarch {
	case "amd64", "":
		machine = 0x8664   // IMAGE_FILE_MACHINE_AMD64
		relocType = 0x0003 // IMAGE_REL_AMD64_ADDR32NB
	case "arm64":
		machine = 0xAA64   // IMAGE_FILE_MACHINE_ARM64
		relocType = 0x0002 // IMAGE_REL_ARM64_ADDR32NB
	default:
		return nil, fmt.Errorf("unsupported Windows COFF architecture: %s", goarch)
	}

	icons, err := buildIconPayloads()
	if err != nil {
		return nil, err
	}
	n := len(icons)

	// Build RT_GROUP_ICON payload (GRPICONDIR: 6-byte header + N * 14-byte GRPICONDIRENTRY)
	var grpBuf bytes.Buffer
	_ = binary.Write(&grpBuf, binary.LittleEndian, uint16(0))
	_ = binary.Write(&grpBuf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&grpBuf, binary.LittleEndian, uint16(n))
	for i, it := range icons {
		dim := uint8(it.size)
		if it.size >= 256 {
			dim = 0
		}
		grpBuf.WriteByte(dim)
		grpBuf.WriteByte(dim)
		grpBuf.WriteByte(0)
		grpBuf.WriteByte(0)
		_ = binary.Write(&grpBuf, binary.LittleEndian, uint16(1))
		_ = binary.Write(&grpBuf, binary.LittleEndian, uint16(32))
		_ = binary.Write(&grpBuf, binary.LittleEndian, uint32(len(it.data)))
		_ = binary.Write(&grpBuf, binary.LittleEndian, uint16(i+1)) // nID = 1..N
	}
	groupPayload := grpBuf.Bytes()

	// Compute deterministic offsets inside .rsrc section:
	// 1) Root Type directory: 16 + 2*8 = 32 bytes (RT_ICON=3, RT_GROUP_ICON=14)
	offRoot := uint32(0)
	offType3 := offRoot + 16 + 2*8
	// 2) Type 3 (RT_ICON) ID directory: 16 + N*8 bytes
	offType14 := offType3 + 16 + uint32(n)*8
	// 3) Type 14 (RT_GROUP_ICON) ID directory: 16 + 1*8 = 24 bytes
	offLangIconsStart := offType14 + 24
	// 4) Language directories: (N + 1) * 24 bytes (each has 16-byte header + 1*8-byte entry)
	offLangGroup := offLangIconsStart + uint32(n)*24
	offDataEntriesStart := offLangGroup + 24
	// 5) IMAGE_RESOURCE_DATA_ENTRY array: (N + 1) * 16 bytes
	offDataEntryGroup := offDataEntriesStart + uint32(n)*16
	offPayloadsStart := alignUp(offDataEntryGroup+16, 8)

	var rsrc bytes.Buffer
	writeDirHeader := func(numIDEntries uint16) {
		_ = binary.Write(&rsrc, binary.LittleEndian, uint32(0)) // Characteristics
		_ = binary.Write(&rsrc, binary.LittleEndian, uint32(0)) // TimeDateStamp
		_ = binary.Write(&rsrc, binary.LittleEndian, uint16(0)) // MajorVersion
		_ = binary.Write(&rsrc, binary.LittleEndian, uint16(0)) // MinorVersion
		_ = binary.Write(&rsrc, binary.LittleEndian, uint16(0)) // NumberOfNamedEntries
		_ = binary.Write(&rsrc, binary.LittleEndian, numIDEntries)
	}
	writeDirEntry := func(id uint32, offset uint32, isSubdir bool) {
		_ = binary.Write(&rsrc, binary.LittleEndian, id)
		if isSubdir {
			offset |= 0x80000000
		}
		_ = binary.Write(&rsrc, binary.LittleEndian, offset)
	}

	// Level 1: Root directory (sorted by ID: 3, 14)
	writeDirHeader(2)
	writeDirEntry(3, offType3, true)
	writeDirEntry(14, offType14, true)

	// Level 2: RT_ICON IDs (1..N)
	writeDirHeader(uint16(n))
	for i := 0; i < n; i++ {
		writeDirEntry(uint32(i+1), offLangIconsStart+uint32(i)*24, true)
	}

	// Level 2: RT_GROUP_ICON ID (1)
	writeDirHeader(1)
	writeDirEntry(1, offLangGroup, true)

	// Level 3: Language directories (0x0409) for icons 1..N and group 1
	for i := 0; i < n; i++ {
		writeDirHeader(1)
		writeDirEntry(0x0409, offDataEntriesStart+uint32(i)*16, false)
	}
	writeDirHeader(1)
	writeDirEntry(0x0409, offDataEntryGroup, false)

	// Compute payload offsets and record relocation sites for each IMAGE_RESOURCE_DATA_ENTRY.OffsetToData
	payloadOffsets := make([]uint32, n+1)
	curOff := offPayloadsStart
	for i, it := range icons {
		payloadOffsets[i] = curOff
		curOff = alignUp(curOff+uint32(len(it.data)), 8)
	}
	payloadOffsets[n] = curOff
	totalRsrcSize := alignUp(curOff+uint32(len(groupPayload)), 8)

	relocVAs := make([]uint32, 0, n+1)
	for i, it := range icons {
		relocVAs = append(relocVAs, uint32(rsrc.Len()))
		_ = binary.Write(&rsrc, binary.LittleEndian, payloadOffsets[i])
		_ = binary.Write(&rsrc, binary.LittleEndian, uint32(len(it.data)))
		_ = binary.Write(&rsrc, binary.LittleEndian, uint32(0))
		_ = binary.Write(&rsrc, binary.LittleEndian, uint32(0))
	}
	relocVAs = append(relocVAs, uint32(rsrc.Len()))
	_ = binary.Write(&rsrc, binary.LittleEndian, payloadOffsets[n])
	_ = binary.Write(&rsrc, binary.LittleEndian, uint32(len(groupPayload)))
	_ = binary.Write(&rsrc, binary.LittleEndian, uint32(0))
	_ = binary.Write(&rsrc, binary.LittleEndian, uint32(0))

	padZero(&rsrc, int(offPayloadsStart)-rsrc.Len())
	for i, it := range icons {
		rsrc.Write(it.data)
		nextOff := totalRsrcSize
		if i+1 < n {
			nextOff = payloadOffsets[i+1]
		} else {
			nextOff = payloadOffsets[n]
		}
		padZero(&rsrc, int(nextOff)-rsrc.Len())
	}
	rsrc.Write(groupPayload)
	padZero(&rsrc, int(totalRsrcSize)-rsrc.Len())
	rsrcBytes := rsrc.Bytes()

	// Assemble COFF object: Header (20) + 1 Section Header (40) + Raw .rsrc + Relocations + 1 Symbol (18) + StringTable (4)
	const rawPtr = uint32(20 + 40)
	relocPtr := rawPtr + uint32(len(rsrcBytes))
	symPtr := relocPtr + uint32(len(relocVAs)*10)

	var coff bytes.Buffer
	// COFF File Header (20 bytes)
	_ = binary.Write(&coff, binary.LittleEndian, machine)
	_ = binary.Write(&coff, binary.LittleEndian, uint16(1))      // NumberOfSections
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))      // TimeDateStamp
	_ = binary.Write(&coff, binary.LittleEndian, symPtr)         // PointerToSymbolTable
	_ = binary.Write(&coff, binary.LittleEndian, uint32(1))      // NumberOfSymbols
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0))      // SizeOfOptionalHeader
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0x0104)) // Characteristics (LINE_NUMS_STRIPPED)

	// Section Header: .rsrc (40 bytes)
	var secName [8]byte
	copy(secName[:], ".rsrc")
	coff.Write(secName[:])
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))               // VirtualSize
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))               // VirtualAddress
	_ = binary.Write(&coff, binary.LittleEndian, uint32(len(rsrcBytes)))  // SizeOfRawData
	_ = binary.Write(&coff, binary.LittleEndian, rawPtr)                  // PointerToRawData
	_ = binary.Write(&coff, binary.LittleEndian, relocPtr)                // PointerToRelocations
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))               // PointerToLineNumbers
	_ = binary.Write(&coff, binary.LittleEndian, uint16(len(relocVAs)))   // NumberOfRelocations
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0))               // NumberOfLineNumbers
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0x40000040))      // IMAGE_SCN_CNT_INITIALIZED_DATA | IMAGE_SCN_MEM_READ

	// Section Raw Data
	coff.Write(rsrcBytes)

	// Relocations (10 bytes each: VirtualAddress(4) + SymbolTableIndex(4) + Type(2))
	for _, va := range relocVAs {
		_ = binary.Write(&coff, binary.LittleEndian, va)
		_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // symbol 0 (.rsrc)
		_ = binary.Write(&coff, binary.LittleEndian, relocType)
	}

	// Symbol Table (1 symbol, 18 bytes)
	coff.Write(secName[:])
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0)) // Value
	_ = binary.Write(&coff, binary.LittleEndian, int16(1))  // SectionNumber = 1
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0)) // Type
	coff.WriteByte(3)                                       // StorageClass = IMAGE_SYM_CLASS_STATIC
	coff.WriteByte(0)                                       // NumberOfAuxSymbols = 0

	// Empty COFF String Table (4 bytes size = 4)
	_ = binary.Write(&coff, binary.LittleEndian, uint32(4))

	return coff.Bytes(), nil
}

func alignUp(v, align uint32) uint32 {
	rem := v % align
	if rem == 0 {
		return v
	}
	return v + (align - rem)
}

func padZero(buf *bytes.Buffer, count int) {
	for i := 0; i < count; i++ {
		buf.WriteByte(0)
	}
}
