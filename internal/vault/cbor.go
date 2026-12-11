package vault

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// CBORPair is one key-value entry in a decoded CBOR map. Using a slice of pairs
// avoids Go map panics when a CBOR map mixes integer, string, or byte keys.
type CBORPair struct {
	Key any
	Val any
}

// CBORMap represents a decoded CBOR map (major type 5).
type CBORMap []CBORPair

func (m CBORMap) lookup(want any) (any, bool) {
	for _, kv := range m {
		switch k := kv.Key.(type) {
		case int64:
			if wk, ok := toInt64(want); ok && k == wk {
				return kv.Val, true
			}
		case string:
			if ws, ok := want.(string); ok && k == ws {
				return kv.Val, true
			}
		}
	}
	return nil, false
}

func (m CBORMap) Int(key any) (int64, bool) {
	v, ok := m.lookup(key)
	if !ok {
		return 0, false
	}
	return toInt64(v)
}

func (m CBORMap) Bytes(key any) ([]byte, bool) {
	v, ok := m.lookup(key)
	if !ok {
		return nil, false
	}
	b, ok := v.([]byte)
	return b, ok
}

func (m CBORMap) Str(key any) (string, bool) {
	v, ok := m.lookup(key)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case uint64:
		if n <= math.MaxInt64 {
			return int64(n), true
		}
	}
	return 0, false
}

// DecodeCBORFirst decodes a single RFC 8949 CBOR data item from the start of
// data and returns both the decoded value and any trailing unconsumed bytes.
// Returning trailing bytes is essential for WebAuthn authenticatorData, where a
// COSE_Key CBOR map may be followed by optional extension CBOR data.
func DecodeCBORFirst(data []byte) (any, []byte, error) {
	return decodeCBORItem(data, 0)
}

func decodeCBORItem(data []byte, depth int) (any, []byte, error) {
	if depth > 32 {
		return nil, nil, errors.New("cbor: max nesting depth exceeded")
	}
	if len(data) == 0 {
		return nil, nil, errors.New("cbor: unexpected EOF")
	}
	ib := data[0]
	major := ib >> 5
	ai := ib & 0x1f
	rest := data[1:]

	if ai == 31 {
		return nil, nil, errors.New("cbor: indefinite-length items not supported")
	}

	val, rest, err := readCBORArg(ai, rest)
	if err != nil {
		return nil, nil, err
	}

	switch major {
	case 0: // unsigned integer
		if val <= math.MaxInt64 {
			return int64(val), rest, nil
		}
		return val, rest, nil
	case 1: // negative integer (-1 - val)
		if val > math.MaxInt64 {
			return nil, nil, errors.New("cbor: negative integer overflow")
		}
		return -1 - int64(val), rest, nil
	case 2: // byte string
		if val > uint64(len(rest)) {
			return nil, nil, errors.New("cbor: truncated byte string")
		}
		out := make([]byte, int(val))
		copy(out, rest[:int(val)])
		return out, rest[int(val):], nil
	case 3: // text string
		if val > uint64(len(rest)) {
			return nil, nil, errors.New("cbor: truncated text string")
		}
		return string(rest[:int(val)]), rest[int(val):], nil
	case 4: // array
		if val > 65536 {
			return nil, nil, errors.New("cbor: array too large")
		}
		arr := make([]any, 0, int(val))
		for i := uint64(0); i < val; i++ {
			elem, r, err := decodeCBORItem(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			arr = append(arr, elem)
			rest = r
		}
		return arr, rest, nil
	case 5: // map
		if val > 65536 {
			return nil, nil, errors.New("cbor: map too large")
		}
		m := make(CBORMap, 0, int(val))
		for i := uint64(0); i < val; i++ {
			k, r, err := decodeCBORItem(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			v, r2, err := decodeCBORItem(r, depth+1)
			if err != nil {
				return nil, nil, err
			}
			m = append(m, CBORPair{Key: k, Val: v})
			rest = r2
		}
		return m, rest, nil
	case 6: // semantic tag: ignore tag number, decode tagged item
		return decodeCBORItem(rest, depth+1)
	case 7: // simple / float
		switch ai {
		case 20:
			return false, rest, nil
		case 21:
			return true, rest, nil
		case 22, 23:
			return nil, rest, nil
		case 25, 26, 27:
			return val, rest, nil
		default:
			return val, rest, nil
		}
	default:
		return nil, nil, fmt.Errorf("cbor: unknown major type %d", major)
	}
}

func readCBORArg(ai byte, data []byte) (uint64, []byte, error) {
	switch {
	case ai < 24:
		return uint64(ai), data, nil
	case ai == 24:
		if len(data) < 1 {
			return 0, nil, errors.New("cbor: truncated 1-byte arg")
		}
		return uint64(data[0]), data[1:], nil
	case ai == 25:
		if len(data) < 2 {
			return 0, nil, errors.New("cbor: truncated 2-byte arg")
		}
		return uint64(binary.BigEndian.Uint16(data[:2])), data[2:], nil
	case ai == 26:
		if len(data) < 4 {
			return 0, nil, errors.New("cbor: truncated 4-byte arg")
		}
		return uint64(binary.BigEndian.Uint32(data[:4])), data[4:], nil
	case ai == 27:
		if len(data) < 8 {
			return 0, nil, errors.New("cbor: truncated 8-byte arg")
		}
		return binary.BigEndian.Uint64(data[:8]), data[8:], nil
	default:
		return 0, nil, fmt.Errorf("cbor: unsupported additional info %d", ai)
	}
}
