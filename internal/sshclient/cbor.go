package sshclient

// Pure-Go CBOR (RFC 8949) codec used by the native CTAP2 `hmac-secret` client.
//
// Only the subset of CBOR required by CTAP2 is supported: unsigned/negative
// integers, byte strings, text strings, arrays, maps (definite length only),
// booleans and null. Maps preserve insertion order via CBORMap so callers can
// emit deterministic, CTAP2-canonical (sorted integer key) messages.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
)

// CBORPair is one key/value entry of a decoded CBOR map.
type CBORPair struct {
	Key any
	Val any
}

// CBORMap is an ordered CBOR map (major type 5).
type CBORMap []CBORPair

// CBORArray is a CBOR array (major type 4).
type CBORArray []any

// Lookup returns the value stored under want (int64 or string key).
func (m CBORMap) Lookup(want any) (any, bool) {
	for _, kv := range m {
		switch k := kv.Key.(type) {
		case int64:
			if wk, ok := asInt64(want); ok && k == wk {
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
	v, ok := m.Lookup(key)
	if !ok {
		return 0, false
	}
	return asInt64(v)
}

func (m CBORMap) Bytes(key any) ([]byte, bool) {
	v, ok := m.Lookup(key)
	if !ok {
		return nil, false
	}
	b, ok := v.([]byte)
	return b, ok
}

func (m CBORMap) Str(key any) (string, bool) {
	v, ok := m.Lookup(key)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func (m CBORMap) Bool(key any) (bool, bool) {
	v, ok := m.Lookup(key)
	if !ok {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

func (m CBORMap) Map(key any) (CBORMap, bool) {
	v, ok := m.Lookup(key)
	if !ok {
		return nil, false
	}
	mm, ok := v.(CBORMap)
	return mm, ok
}

func (m CBORMap) Array(key any) (CBORArray, bool) {
	v, ok := m.Lookup(key)
	if !ok {
		return nil, false
	}
	a, ok := v.(CBORArray)
	return a, ok
}

func asInt64(v any) (int64, bool) {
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

// cborEncode serialises a single CBOR data item.
func cborEncode(v any) []byte {
	var buf bytes.Buffer
	writeCBOR(&buf, v)
	return buf.Bytes()
}

func writeCBOR(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case nil:
		buf.WriteByte(0xf6)
	case bool:
		if t {
			buf.WriteByte(0xf5)
		} else {
			buf.WriteByte(0xf4)
		}
	case int:
		writeCBORInt(buf, int64(t))
	case int64:
		writeCBORInt(buf, t)
	case uint64:
		writeCBORUint(buf, t)
	case string:
		writeCBORBytes(buf, 3, []byte(t))
	case []byte:
		writeCBORBytes(buf, 2, t)
	case CBORArray:
		writeCBORHead(buf, 4, uint64(len(t)))
		for _, e := range t {
			writeCBOR(buf, e)
		}
	case []any:
		writeCBORHead(buf, 4, uint64(len(t)))
		for _, e := range t {
			writeCBOR(buf, e)
		}
	case CBORMap:
		pairs := sortedCBORPairs(t)
		writeCBORHead(buf, 5, uint64(len(pairs)))
		for _, kv := range pairs {
			writeCBOR(buf, kv.Key)
			writeCBOR(buf, kv.Val)
		}
	default:
		panic(fmt.Sprintf("cbor: unsupported type %T", v))
	}
}

func writeCBORInt(buf *bytes.Buffer, n int64) {
	if n < 0 {
		// major type 1: -1 - n (so -1 -> arg 0, -2 -> arg 1, ...)
		writeCBORHead(buf, 1, uint64(-1-n))
		return
	}
	writeCBORHead(buf, 0, uint64(n))
}

func writeCBORUint(buf *bytes.Buffer, n uint64) {
	writeCBORHead(buf, 0, n)
}

func writeCBORHead(buf *bytes.Buffer, major byte, n uint64) {
	switch {
	case n < 24:
		buf.WriteByte(major<<5 | byte(n))
	case n <= math.MaxUint8:
		buf.WriteByte(major<<5 | 24)
		buf.WriteByte(byte(n))
	case n <= math.MaxUint16:
		buf.WriteByte(major<<5 | 25)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(n))
		buf.Write(b[:])
	case n <= math.MaxUint32:
		buf.WriteByte(major<<5 | 26)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n))
		buf.Write(b[:])
	default:
		buf.WriteByte(major<<5 | 27)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], n)
		buf.Write(b[:])
	}
}

func writeCBORBytes(buf *bytes.Buffer, major byte, b []byte) {
	writeCBORHead(buf, major, uint64(len(b)))
	buf.Write(b)
}

// sortedCBORPairs returns the map pairs in CTAP2 canonical order: integer keys
// ascending, then string keys by (length, bytes). CTAP2 request/response maps in
// this codebase use only these key types.
func sortedCBORPairs(m CBORMap) CBORMap {
	out := append(CBORMap(nil), m...)
	sort.SliceStable(out, func(i, j int) bool {
		return cborKeyLess(out[i].Key, out[j].Key)
	})
	return out
}

func cborKeyLess(a, b any) bool {
	ai, aInt := asInt64(a)
	bi, bInt := asInt64(b)
	if aInt && bInt {
		// CTAP2 canonical order: non-negative (major 0) before negative
		// (major 1); within major 1, -1 encodes 0x20 < -2 (0x21) < -3 (0x22).
		aNeg := ai < 0
		bNeg := bi < 0
		if aNeg != bNeg {
			return !aNeg
		}
		if aNeg {
			return (-1 - ai) < (-1 - bi)
		}
		return ai < bi
	}
	if aInt != bInt {
		return aInt // integer keys before string keys
	}
	as, aok := a.(string)
	bs, bok := b.(string)
	if !aok || !bok {
		return false
	}
	if len(as) != len(bs) {
		return len(as) < len(bs)
	}
	return as < bs
}

// cborDecode decodes a single CBOR data item from data, returning the value and
// the trailing unconsumed bytes.
func cborDecode(data []byte) (any, []byte, error) {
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
	case 1: // negative integer: -1 - val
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
		arr := make(CBORArray, 0, int(val))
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
	case 6: // semantic tag: ignore tag, decode the tagged item
		return decodeCBORItem(rest, depth+1)
	case 7: // simple / float
		switch ai {
		case 20:
			return false, rest, nil
		case 21:
			return true, rest, nil
		case 22, 23:
			return nil, rest, nil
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
