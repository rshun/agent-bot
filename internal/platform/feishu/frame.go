package feishu

import (
	"encoding/binary"
	"errors"
	"strconv"
	"sync"
	"time"
)

const (
	frameMethodControl int32 = 0
	frameMethodData    int32 = 1

	headerType      = "type"
	headerMessageID = "message_id"
	headerSum       = "sum"
	headerSeq       = "seq"
	headerBizRT     = "biz_rt"
)

// pbHeader corresponds to pbbp2.Header (1: key, 2: value).
type pbHeader struct {
	Key   string
	Value string
}

// pbFrame corresponds to Feishu/Lark's WebSocket binary wire message pbbp2.Frame.
type pbFrame struct {
	SeqID           uint64
	LogID           uint64
	Service         int32
	Method          int32
	Headers         []pbHeader
	PayloadEncoding string
	PayloadType     string
	Payload         []byte
	LogIDNew        string
}

func (f *pbFrame) headerVal(key string) string {
	for _, h := range f.Headers {
		if h.Key == key {
			return h.Value
		}
	}
	return ""
}

// marshalFrame encodes f in Protobuf v2 wire format (always writing required fields 1..4).
func marshalFrame(f pbFrame) []byte {
	var buf []byte
	// 1: required uint64 SeqID
	buf = appendTag(buf, 1, 0)
	buf = binary.AppendUvarint(buf, f.SeqID)
	// 2: required uint64 LogID
	buf = appendTag(buf, 2, 0)
	buf = binary.AppendUvarint(buf, f.LogID)
	// 3: required int32 service
	buf = appendTag(buf, 3, 0)
	buf = binary.AppendUvarint(buf, uint64(uint32(f.Service)))
	// 4: required int32 method
	buf = appendTag(buf, 4, 0)
	buf = binary.AppendUvarint(buf, uint64(uint32(f.Method)))
	// 5: repeated Header headers
	for _, h := range f.Headers {
		var hb []byte
		hb = appendTag(hb, 1, 2)
		hb = appendBytes(hb, []byte(h.Key))
		hb = appendTag(hb, 2, 2)
		hb = appendBytes(hb, []byte(h.Value))
		buf = appendTag(buf, 5, 2)
		buf = appendBytes(buf, hb)
	}
	if f.PayloadEncoding != "" {
		buf = appendTag(buf, 6, 2)
		buf = appendBytes(buf, []byte(f.PayloadEncoding))
	}
	if f.PayloadType != "" {
		buf = appendTag(buf, 7, 2)
		buf = appendBytes(buf, []byte(f.PayloadType))
	}
	if len(f.Payload) > 0 {
		buf = appendTag(buf, 8, 2)
		buf = appendBytes(buf, f.Payload)
	}
	if f.LogIDNew != "" {
		buf = appendTag(buf, 9, 2)
		buf = appendBytes(buf, []byte(f.LogIDNew))
	}
	return buf
}

func unmarshalFrame(data []byte) (pbFrame, error) {
	var f pbFrame
	i := 0
	for i < len(data) {
		tag, n := binary.Uvarint(data[i:])
		if n <= 0 {
			return pbFrame{}, errors.New("invalid protobuf tag")
		}
		i += n
		fieldNum := tag >> 3
		wireType := tag & 7
		switch wireType {
		case 0: // varint
			val, vn := binary.Uvarint(data[i:])
			if vn <= 0 {
				return pbFrame{}, errors.New("invalid protobuf varint")
			}
			i += vn
			switch fieldNum {
			case 1:
				f.SeqID = val
			case 2:
				f.LogID = val
			case 3:
				f.Service = int32(val)
			case 4:
				f.Method = int32(val)
			}
		case 2: // length-delimited
			ln, lnBytes := binary.Uvarint(data[i:])
			if lnBytes <= 0 || ln > uint64(len(data)-i-lnBytes) {
				return pbFrame{}, errors.New("invalid protobuf length")
			}
			i += lnBytes
			chunk := data[i : i+int(ln)]
			i += int(ln)
			switch fieldNum {
			case 5:
				hdr, err := unmarshalHeader(chunk)
				if err != nil {
					return pbFrame{}, err
				}
				f.Headers = append(f.Headers, hdr)
			case 6:
				f.PayloadEncoding = string(chunk)
			case 7:
				f.PayloadType = string(chunk)
			case 8:
				f.Payload = append([]byte(nil), chunk...)
			case 9:
				f.LogIDNew = string(chunk)
			}
		case 1: // 64-bit
			if len(data)-i < 8 {
				return pbFrame{}, errors.New("truncated 64-bit field")
			}
			i += 8
		case 5: // 32-bit
			if len(data)-i < 4 {
				return pbFrame{}, errors.New("truncated 32-bit field")
			}
			i += 4
		default:
			return pbFrame{}, errors.New("unsupported protobuf wire type")
		}
	}
	return f, nil
}

func unmarshalHeader(data []byte) (pbHeader, error) {
	var h pbHeader
	i := 0
	for i < len(data) {
		tag, n := binary.Uvarint(data[i:])
		if n <= 0 {
			return pbHeader{}, errors.New("invalid header tag")
		}
		i += n
		fieldNum := tag >> 3
		wireType := tag & 7
		switch wireType {
		case 2:
			ln, lnBytes := binary.Uvarint(data[i:])
			if lnBytes <= 0 || ln > uint64(len(data)-i-lnBytes) {
				return pbHeader{}, errors.New("invalid header length")
			}
			i += lnBytes
			val := string(data[i : i+int(ln)])
			i += int(ln)
			switch fieldNum {
			case 1:
				h.Key = val
			case 2:
				h.Value = val
			}
		case 0:
			_, vn := binary.Uvarint(data[i:])
			if vn <= 0 {
				return pbHeader{}, errors.New("invalid header varint")
			}
			i += vn
		default:
			return pbHeader{}, errors.New("unsupported header wire type")
		}
	}
	return h, nil
}

func appendTag(dst []byte, fieldNum uint64, wireType uint64) []byte {
	return binary.AppendUvarint(dst, (fieldNum<<3)|wireType)
}

func appendBytes(dst []byte, b []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}

type partialMessage struct {
	parts     [][]byte
	received  int
	expiresAt time.Time
}

type frameAssembler struct {
	mu    sync.Mutex
	items map[string]*partialMessage
}

func newFrameAssembler() *frameAssembler {
	return &frameAssembler{items: make(map[string]*partialMessage)}
}

// combine returns (payload, true) once all fragments of a message have arrived.
func (a *frameAssembler) combine(msgID string, sum, seq int, payload []byte) ([]byte, bool) {
	if sum <= 1 || msgID == "" {
		return payload, true
	}
	if sum > 128 || seq < 0 || seq >= sum {
		return nil, false
	}
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, v := range a.items {
		if now.After(v.expiresAt) {
			delete(a.items, k)
		}
	}
	pm, ok := a.items[msgID]
	if !ok || len(pm.parts) != sum {
		pm = &partialMessage{
			parts:     make([][]byte, sum),
			expiresAt: now.Add(30 * time.Second),
		}
		a.items[msgID] = pm
	}
	if pm.parts[seq] == nil {
		pm.parts[seq] = append([]byte(nil), payload...)
		pm.received++
	}
	if pm.received < sum {
		return nil, false
	}
	delete(a.items, msgID)
	var total int
	for _, p := range pm.parts {
		total += len(p)
	}
	out := make([]byte, 0, total)
	for _, p := range pm.parts {
		out = append(out, p...)
	}
	return out, true
}

func parsePositiveInt(s string, fallback int) int {
	if s == "" {
		return fallback
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return fallback
	}
	return v
}
