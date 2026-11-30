package gluesysredis

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

func TestEncodeCommandIsRESPArrayOfBulkStrings(t *testing.T) {
	got := string(EncodeCommand("TS.RANGE", "keti.job.j.device_read_bytes", "1", "2"))
	want := "*4\r\n$8\r\nTS.RANGE\r\n$28\r\nketi.job.j.device_read_bytes\r\n$1\r\n1\r\n$1\r\n2\r\n"
	if got != want {
		t.Fatalf("EncodeCommand =\n%q\nwant\n%q", got, want)
	}
}

func TestDecodeSimpleStringIntegerAndError(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("+OK\r\n:150\r\n-ERR unknown command\r\n"))
	v, err := Decode(r)
	if err != nil || v.Str != "OK" {
		t.Fatalf("simple string: %+v err=%v", v, err)
	}
	v, err = Decode(r)
	if err != nil || v.Int != 150 {
		t.Fatalf("integer: %+v err=%v", v, err)
	}
	if _, err = Decode(r); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("error reply must surface as error, got %v", err)
	}
}

func TestDecodeBulkStringAndNull(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("$5\r\nhello\r\n$-1\r\n"))
	v, err := Decode(r)
	if err != nil || v.Str != "hello" || v.Null {
		t.Fatalf("bulk: %+v err=%v", v, err)
	}
	v, err = Decode(r)
	if err != nil || !v.Null {
		t.Fatalf("null bulk must decode as Null, got %+v err=%v", v, err)
	}
}

// TS.RANGE 응답은 [[ts, "value"], …] 중첩 배열이다.
func TestDecodeNestedArrayLikeTSRange(t *testing.T) {
	raw := "*2\r\n*2\r\n:1793852807000\r\n$8\r\n37748736\r\n*2\r\n:1793852867000\r\n$9\r\n209715200\r\n"
	v, err := Decode(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(v.Array) != 2 {
		t.Fatalf("want 2 samples, got %d", len(v.Array))
	}
	if v.Array[0].Array[0].Int != 1793852807000 || v.Array[0].Array[1].Str != "37748736" {
		t.Fatalf("first sample wrong: %+v", v.Array[0])
	}
}

// 서버가 끊기거나 잘린 응답을 주면 패닉 없이 오류여야 한다.
func TestDecodeTruncatedIsError(t *testing.T) {
	for _, raw := range []string{"", "$5\r\nhel", "*2\r\n:1\r\n", "x\r\n"} {
		if _, err := Decode(bufio.NewReader(strings.NewReader(raw))); err == nil {
			t.Fatalf("raw %q: want error", raw)
		}
	}
}

func TestConnDoSendsCommandAndReadsReply(t *testing.T) {
	var sent bytes.Buffer
	rw := &fakeConn{Reader: strings.NewReader("$2\r\nok\r\n"), Writer: &sent}
	c := newConn(rw)
	v, err := c.do("PING")
	if err != nil || v.Str != "ok" {
		t.Fatalf("do: %+v err=%v", v, err)
	}
	if sent.String() != "*1\r\n$4\r\nPING\r\n" {
		t.Fatalf("sent %q", sent.String())
	}
}
