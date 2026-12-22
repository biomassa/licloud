package apple

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// The slice of protobuf wire format Apple's push websocket speaks: varints and
// length-delimited fields. Anything else is an error, because in a private
// protocol a surprise means we no longer understand it.

type pbField struct {
	num   int
	isInt bool
	n     uint64
	b     []byte
}

func pbBytes(field int, v []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(field)<<3|2)
	out = binary.AppendUvarint(out, uint64(len(v)))
	return append(out, v...)
}

func pbUint(field int, v uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field)<<3), v)
}

func pbDecode(data []byte) ([]pbField, error) {
	var out []pbField
	next := func() (uint64, error) {
		v, n := binary.Uvarint(data)
		if n <= 0 {
			return 0, errors.New("malformed protobuf varint")
		}
		data = data[n:]
		return v, nil
	}
	for len(data) > 0 {
		key, err := next()
		if err != nil {
			return nil, err
		}
		f := pbField{num: int(key >> 3)}
		v, err := next()
		if err != nil {
			return nil, err
		}
		switch key & 7 {
		case 0:
			f.isInt, f.n = true, v
		case 2:
			if v > uint64(len(data)) {
				return nil, errors.New("truncated protobuf field")
			}
			f.b, data = data[:v], data[v:]
		default:
			return nil, fmt.Errorf("unsupported protobuf wire type %d", key&7)
		}
		out = append(out, f)
	}
	return out, nil
}

func pbFirst(fields []pbField, num int) (pbField, bool) {
	for _, f := range fields {
		if f.num == num {
			return f, true
		}
	}
	return pbField{}, false
}

const pushConnectionTTL = 86400

// encodeConnection is the bootstrap message; its hex form is the websocket path.
func encodeConnection(publicKey, nonce, derSignature []byte) []byte {
	sig := append([]byte{0x01, 0x03}, derSignature...)
	inner := pbBytes(1, publicKey)
	inner = append(inner, pbBytes(2, nonce)...)
	inner = append(inner, pbBytes(3, sig)...)
	inner = append(inner, pbBytes(5, pbUint(1, pushConnectionTTL))...)
	return pbBytes(1, inner)
}

func encodeWebFilter(topic string) []byte { return pbBytes(3, pbBytes(1, []byte(topic))) }

func encodeAck(topic []byte, id uint64) []byte {
	return pbBytes(2, append(pbBytes(1, topic), pbUint(2, id)...))
}

type pushConnection struct {
	tokenB64      string
	status        uint64
	serverSeconds uint64
	hasServerTime bool
}

type pushMessage struct {
	topic, payload []byte
	id             uint64
}

type serverMessage struct {
	connection   *pushConnection
	push         *pushMessage
	subscription *uint64 // status
}

func decodeServerMessage(data []byte) (*serverMessage, error) {
	top, err := pbDecode(data)
	if err != nil {
		return nil, err
	}
	out := &serverMessage{}
	for _, f := range top {
		if f.isInt || (f.num != 1 && f.num != 2 && f.num != 3) {
			continue
		}
		in, err := pbDecode(f.b)
		if err != nil {
			return nil, err
		}
		get := func(n int) pbField { v, _ := pbFirst(in, n); return v }
		switch f.num {
		case 1:
			ts, ok := pbFirst(in, 3)
			out.connection = &pushConnection{string(get(1).b), get(2).n, ts.n, ok}
		case 2:
			out.push = &pushMessage{topic: get(1).b, id: get(2).n, payload: get(4).b}
		case 3:
			s := get(3).n
			out.subscription = &s
		}
	}
	return out, nil
}
