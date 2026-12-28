package codec

import (
	"encoding/binary"
	"io"
	"os"
)

// MP4Inspection summarizes the top-level ISO BMFF boxes found in a segment file.
type MP4Inspection struct {
	HasFTYP    bool
	HasMOOV    bool
	MoofCount  int
	MdatCount  int
	ValidBytes int64
	FileBytes  int64
}

// Recoverable reports whether a partial or finalized MP4 contains enough valid
// header/media boxes to be playable during crash recovery.
func (m MP4Inspection) Recoverable() bool {
	if !m.HasFTYP || !m.HasMOOV {
		return false
	}
	// Fragmented MP4 has moof + mdat; regular MP4 has moov + mdat.
	return m.MdatCount > 0 || m.MoofCount > 0
}

// InspectMP4 walks top-level ISO BMFF boxes in pure Go so crash recovery can
// distinguish playable partial fragmented MP4s from empty/corrupted stubs
// without spawning external processes.
func InspectMP4(path string) (MP4Inspection, error) {
	var res MP4Inspection
	f, err := os.Open(path)
	if err != nil {
		return res, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return res, err
	}
	res.FileBytes = st.Size()

	var off int64
	var hdr [16]byte
	for off+8 <= res.FileBytes {
		if _, err := f.ReadAt(hdr[:8], off); err != nil && err != io.EOF {
			return res, err
		}
		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])
		headerLen := int64(8)

		if size == 1 {
			if off+16 > res.FileBytes {
				break
			}
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				break
			}
			size = int64(binary.BigEndian.Uint64(hdr[8:16]))
			headerLen = 16
		} else if size == 0 {
			size = res.FileBytes - off
		}

		if size < headerLen || off+size > res.FileBytes {
			// Truncated trailing box: keep everything valid before it.
			break
		}

		switch typ {
		case "ftyp":
			res.HasFTYP = true
		case "moov":
			res.HasMOOV = true
		case "moof":
			res.MoofCount++
		case "mdat":
			res.MdatCount++
		}
		off += size
		res.ValidBytes = off
	}
	return res, nil
}
