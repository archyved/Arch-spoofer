package rbx

import "errors"

var errLZ4Corrupt = errors.New("lz4: corrupt block")

// lz4Decode decodes a raw LZ4 block (no frame header), as used by the Roblox
// binary format. dstLen is the expected uncompressed size from the chunk header.
func lz4Decode(src []byte, dstLen int) ([]byte, error) {
	dst := make([]byte, 0, dstLen)
	i := 0
	for i < len(src) {
		token := src[i]
		i++

		lit := int(token >> 4)
		if lit == 15 {
			for {
				if i >= len(src) {
					return nil, errLZ4Corrupt
				}
				b := src[i]
				i++
				lit += int(b)
				if b != 255 {
					break
				}
			}
		}
		if i+lit > len(src) {
			return nil, errLZ4Corrupt
		}
		dst = append(dst, src[i:i+lit]...)
		i += lit
		if i >= len(src) {
			break // last sequence has literals only
		}

		if i+2 > len(src) {
			return nil, errLZ4Corrupt
		}
		offset := int(src[i]) | int(src[i+1])<<8
		i += 2
		if offset == 0 || offset > len(dst) {
			return nil, errLZ4Corrupt
		}

		matchLen := int(token & 15)
		if matchLen == 15 {
			for {
				if i >= len(src) {
					return nil, errLZ4Corrupt
				}
				b := src[i]
				i++
				matchLen += int(b)
				if b != 255 {
					break
				}
			}
		}
		matchLen += 4

		start := len(dst) - offset
		for k := 0; k < matchLen; k++ {
			dst = append(dst, dst[start+k])
		}
	}
	if len(dst) != dstLen {
		return nil, errLZ4Corrupt
	}
	return dst, nil
}
