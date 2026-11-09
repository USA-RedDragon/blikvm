package ve

// Structures of include/uapi/linux/sun50i-ve.h, ABI version 1. The layouts
// are fixed (no padding) and the same on 32 and 64 bit.

const (
	abiVersion = 1

	capJPEGDecode = 1 << 0
	capH264Encode = 1 << 1
	capH264CABAC  = 1 << 2

	configEncode = 1 << 0
	configCABAC  = 1 << 1

	encKey        = 1 << 0
	encWideSearch = 1 << 1

	iocMagic = 0xBB
)

type abiInfo struct {
	ABIVersion   uint32
	Caps         uint32
	HWVersion    uint32
	HWID         [2]uint32
	ModClockHz   uint32
	MinWidth     uint32
	MinHeight    uint32
	MaxWidth     uint32
	MaxHeight    uint32
	MaxSurfaces  uint32
	MaxUnits     uint32
	MaxUnitBytes uint32
	MaxJPEGBytes uint32
	MaxSessions  uint32
	MinEncWidth  uint32
	MinEncHeight uint32
	MaxPasses    uint32
	Reserved     [14]uint32
}

type abiConfig struct {
	Width        uint32
	Height       uint32
	Flags        uint32
	NumSurfaces  uint32
	Status       uint32
	LumaStride   uint32
	LumaRows     uint32
	ChromaStride uint32
	ChromaOffset uint32
	SurfaceBytes uint32
	StreamBytes  uint32
	Reserved     [13]uint32
}

type abiDecode struct {
	JPEG        uint64
	JPEGBytes   uint32
	Surface     uint32
	Flags       uint32
	Status      uint32
	Width       uint32
	Height      uint32
	Subsampling uint32
	HWStatus    uint32
	HWTimeNs    uint64
	Reserved    [8]uint32
}

type abiEncode struct {
	Flags          uint32
	Surface        uint32
	ReferencePass  uint32
	QP             uint32
	CABACInitIDC   uint32
	DeblockIDC     uint32
	AlphaOffset    int32
	BetaOffset     int32
	NumUnits       uint32
	UnitBits       [MaxUnits]uint32
	Reserved0      uint32
	Headers        uint64
	Stream         uint64
	StreamCapacity uint32
	Status         uint32
	PassID         uint32
	BytesUsed      uint32
	HWStatus       uint32
	Stat           [4]uint32
	Reserved1      uint32
	HWTimeNs       uint64
	Reserved       [8]uint32
}

type abiSurfaceIO struct {
	Data     uint64
	Bytes    uint32
	Surface  uint32
	Flags    uint32
	Status   uint32
	Reserved [4]uint32
}

// Request numbers, as _IOR and _IOWR build them: direction, size, magic,
// number. The sizes are checked against the header in the tests.
const (
	iocRead      = 2
	iocReadWrite = 3

	iocDirShift  = 30
	iocSizeShift = 16
	iocTypeShift = 8

	iocInfo         uintptr = iocRead<<iocDirShift | 128<<iocSizeShift | iocMagic<<iocTypeShift
	iocConfigure    uintptr = iocReadWrite<<iocDirShift | 96<<iocSizeShift | iocMagic<<iocTypeShift | 1
	iocDecode       uintptr = iocReadWrite<<iocDirShift | 80<<iocSizeShift | iocMagic<<iocTypeShift | 2
	iocEncode       uintptr = iocReadWrite<<iocDirShift | 152<<iocSizeShift | iocMagic<<iocTypeShift | 3
	iocSurfaceWrite uintptr = iocReadWrite<<iocDirShift | 40<<iocSizeShift | iocMagic<<iocTypeShift | 4
	iocSurfaceRead  uintptr = iocReadWrite<<iocDirShift | 40<<iocSizeShift | iocMagic<<iocTypeShift | 5
)
