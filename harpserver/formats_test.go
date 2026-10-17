package harpserver

import (
	"bytes"
	"net/http"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/protobuf/proto"
)

// Serialize every emitted message: in-memory stubs alone miss protobuf's
// rejection of invalid UTF-8 in the deprecated body string field.
type wireProxyClient struct {
	stubProxyClient
	messages []*pb.HTTPResponse
}

func (s *wireProxyClient) Send(msg *pb.ClientMessage) error {
	wire, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	var decoded pb.ClientMessage
	if err := proto.Unmarshal(wire, &decoded); err != nil {
		return err
	}
	s.messages = append(s.messages, decoded.GetHttpResponse())
	return nil
}

func TestBackendBinaryFormatsOverProtobuf(t *testing.T) {
	payload := []byte{0, 0xff, 0xfe, 0x80, 0xc3, 0xa4}
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "buffered", true: "streaming"}[streaming], func(t *testing.T) {
			stub := &wireProxyClient{}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("Set-Cookie", "a=1")
				w.Header().Add("Set-Cookie", "b=2")
				w.Header().Set("Content-Type", "application/cbor")
				if streaming {
					w.(http.Flusher).Flush()
				}
				// Split a UTF-8 code point across chunks, alongside binary bytes.
				w.Write(payload[:5])
				w.Write(payload[5:])
			})
			server := &BackendServer{}
			server.handleRequest(stub, &pb.HTTPRequest{Method: "GET", Url: "http://local/data", RequestId: "formats", Timestamp: time.Now().UnixNano()},
				map[string]RouteConfig{"/data": {Handler: handler, Streaming: streaming, StreamType: pb.StreamTypeCBOR}}, &sync.Mutex{}, nil, nil)
			if len(stub.messages) == 0 {
				t.Fatal("no serializable response")
			}
			var body []byte
			for _, msg := range stub.messages {
				body = append(body, pb.BodyBytesFromProto(msg.Body, msg.BodyBytes)...)
			}
			if !bytes.Equal(body, payload) {
				t.Fatalf("body = %x, want %x", body, payload)
			}
			cookies := pb.HTTPHeaderFromProto(stub.messages[0].Headers, stub.messages[0].HeaderValues).Values("Set-Cookie")
			if len(cookies) != 2 {
				t.Fatalf("cookies lost: %v", cookies)
			}
			if streaming && stub.messages[len(stub.messages)-1].Headers[pb.StreamEndHeader] != "1" {
				t.Fatal("missing stream end")
			}
		})
	}
}

func TestRemoteHelperBinaryResponseOverProtobuf(t *testing.T) {
	payload := []byte{0xff, 0, 0x80}
	stub := &wireProxyClient{}
	helper := &RemoteHelper{}
	if err := helper.sendResponse(stub, &pb.HTTPRequest{RequestId: "binary"}, time.Now(), 200, nil, string(payload), nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stub.messages[0].BodyBytes, payload) {
		t.Fatal("binary body lost")
	}
}
