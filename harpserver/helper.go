// harpserver/helper.go
// RemoteHelper enables lightweight, function-based backend helpers to register
// with a HARP proxy and handle requests locally. It is designed for helpers
// running behind NAT or on home networks (e.g. a MacBook running Home Assistant
// integrations) that expose local resources to a publicly hosted HARP server.
package harpserver

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	pb "github.com/SimonWaldherr/HARP/harp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

// HelperHandlerFunc processes an incoming HTTP request and returns a status
// code, response headers, and response body string. Use it to implement
// lightweight route handlers without standing up a full HTTP server.
type HelperHandlerFunc func(r *http.Request) (statusCode int, headers map[string]string, body string)

// HelperStreamHandlerFunc processes an incoming request and can send multiple
// response chunks for long-lived/streaming upstreams (e.g. SSE or token streams).
type HelperStreamHandlerFunc func(
	r *http.Request,
	send func(statusCode int, headers map[string]string, body string, end bool) error,
) error

// HelperRoute binds a URL path prefix to a HelperHandlerFunc.
type HelperRoute struct {
	// Name is a human-readable identifier for this route.
	Name string
	// Path is the URL path prefix that will be registered with the HARP proxy.
	Path string
	// Handler is called for every request whose URL path matches this route.
	Handler HelperHandlerFunc
	// StreamHandler is called for streaming routes and may emit multiple chunks.
	StreamHandler HelperStreamHandlerFunc
	// StreamType selects response defaults for streaming routes.
	// See harp.ParseStreamType for presets and supported MIME type aliases.
	StreamType string
}

// RemoteHelper connects to a HARP proxy and dispatches incoming HTTP requests
// to registered handler functions. It is optimised for "remote helper" use
// cases where a small agent on a private network (e.g. a home MacBook) needs
// to expose local services (Home Assistant, local scripts, IoT devices, …) to
// a publicly reachable HARP instance.
//
// Auto-reconnect is built in: if the gRPC stream drops the helper will wait
// a jittered exponential delay and then re-register all routes transparently.
type RemoteHelper struct {
	Workers      *WorkerOptions
	Registration *RegistrationOptions
	// ProxyURLs supplies optional fallback relays after ProxyURL.
	ProxyURLs []string
	// Identity and TLS are opt-in; nil preserves legacy connections.
	Identity *IdentityOptions
	TLS      *TLSOptions
	// Name identifies this helper on the HARP proxy.
	Name string
	// ProxyURL is the address of the HARP proxy gRPC server, e.g. "example.com:50054".
	ProxyURL string
	// Key is the authentication key used during registration.
	Key string
	// Domain is the regex matched against the request's domain (e.g. ".*").
	Domain string
	// Routes contains the registered path→handler mappings.
	Routes []HelperRoute
	// ReconnectInterval is the initial reconnect delay (default: 5s).
	ReconnectInterval time.Duration
}

// Register adds a route handler to the RemoteHelper.
// path is the URL path prefix, name is a descriptive label, and fn handles
// each incoming request.
func (h *RemoteHelper) Register(path, name string, fn HelperHandlerFunc) {
	h.Routes = append(h.Routes, HelperRoute{Name: name, Path: path, Handler: fn})
}

// RegisterStream adds a streaming route handler that can emit multiple response
// chunks for a single request.
func (h *RemoteHelper) RegisterStream(path, name string, fn HelperStreamHandlerFunc) {
	h.RegisterStreamType(path, name, pb.StreamTypeChunked, fn)
}

// RegisterStreamType adds a streaming route handler with an explicit stream
// type. Use harp.StreamTypeSSE for Server-Sent Events, harp.StreamTypeNDJSON
// for newline-delimited JSON, or harp.StreamTypeText for text streams.
func (h *RemoteHelper) RegisterStreamType(path, name, streamType string, fn HelperStreamHandlerFunc) {
	h.Routes = append(h.Routes, HelperRoute{Name: name, Path: path, StreamHandler: fn, StreamType: normalizeStreamType(streamType)})
}

// RegisterSSE adds a Server-Sent Events route handler.
func (h *RemoteHelper) RegisterSSE(path, name string, fn HelperStreamHandlerFunc) {
	h.RegisterStreamType(path, name, pb.StreamTypeSSE, fn)
}

// ListenAndServe connects to the HARP proxy, registers all routes, and
// processes incoming requests. It blocks indefinitely and automatically
// reconnects on stream failure.
func (h *RemoteHelper) ListenAndServe() error {
	return h.ListenAndServeContext(context.Background())
}

// ListenAndServeContext is the context-cancellable variant of ListenAndServe.
// It retains one gRPC ClientConn across stream reconnects.
func (h *RemoteHelper) ListenAndServeContext(ctx context.Context) error {
	if _, _, err := h.Workers.limits(); err != nil {
		return err
	}
	interval := h.ReconnectInterval
	if interval <= 0 {
		interval = defaultReconnectInterval
	}
	return serveWithFailover(ctx, h.ProxyURL, h.ProxyURLs, h.TLS, h.Identity, interval, true, h.serveConnection)
}

// connectOnce performs a single connection attempt, registers all routes and
// serves requests until the stream is closed or an error occurs.
func (h *RemoteHelper) connectOnce() error {
	conn, err := newHarpClientConn(h.ProxyURL, h.ReconnectInterval, h.TLS)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = h.serveConnection(context.Background(), conn)
	return err
}

func (h *RemoteHelper) serveConnection(ctx context.Context, conn *grpc.ClientConn) (time.Duration, error) {
	workerCount, workerCapacity, err := h.Workers.limits()
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Bound handshake time even against older or unavailable proxies.
	stopHandshake := func() {}
	if h.Identity != nil || h.Registration != nil || len(h.ProxyURLs) > 0 {
		timer := time.AfterFunc(30*time.Second, cancel)
		stopHandshake = func() { timer.Stop() }
	}
	defer stopHandshake()
	stream, err := pb.NewHarpServiceClient(conn).Proxy(ctx, grpc.WaitForReady(true))
	if err != nil {
		return 0, err
	}

	// Build route list for registration.
	protoRoutes := make([]*pb.Route, 0, len(h.Routes))
	for _, r := range h.Routes {
		protoRoutes = append(protoRoutes, &pb.Route{
			Name:   r.Name,
			Path:   r.Path,
			Domain: h.Domain,
		})
	}

	reg := &pb.Registration{
		Name:                     h.Name,
		Domain:                   h.Domain,
		Key:                      h.Key,
		Routes:                   protoRoutes,
		SupportsHttpTrailers:     true,
		SupportsStreamingUploads: true,
	}
	result, err := registerServices(stream, reg, h.Identity, h.Registration)
	if err != nil {
		return 0, err
	}
	stopHandshake()
	registeredAt := time.Now()
	log.Printf("RemoteHelper %s registered with %d route(s)", h.Name, len(reg.Routes))

	// Build a fast path→handler lookup map.
	routeMap := make(map[string]HelperRoute, len(h.Routes))
	for _, r := range h.Routes {
		routeMap[r.Path] = r
	}
	var sendMu sync.Mutex
	uploads := newUploadManager(ctx, func(control *pb.HTTPUploadControl) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_HttpUploadControl{HttpUploadControl: control}})
	})
	defer uploads.close()
	lease := startLeaseSession(ctx, cancel, stream, &sendMu, result, h.Registration)
	defer lease.close()
	workers := newRequestWorkers(ctx, workerCount, workerCapacity, func(req *pb.HTTPRequest) {
		h.handleRequest(stream, req, routeMap, &sendMu, uploads)
	})
	defer func() { cancel(); workers.close() }()

	for {
		msg, err := stream.Recv()
		if err != nil {
			return time.Since(registeredAt), err
		}
		if renewal := msg.GetLeaseResult(); renewal != nil {
			if err := lease.acknowledge(renewal); err != nil {
				return time.Since(registeredAt), err
			}
			continue
		}
		if frame := msg.GetHttpUpload(); frame != nil {
			uploads.deliver(frame)
			continue
		}
		reqProto := msg.GetHttpRequest()
		if reqProto == nil {
			continue
		}
		if reqProto.StreamingBody && uploads.register(reqProto.RequestId) == nil {
			return time.Since(registeredAt), fmt.Errorf("duplicate upload request ID")
		}
		if !workers.dispatch(reqProto) {
			if reader := uploads.get(reqProto.RequestId); reader != nil {
				_ = reader.Close()
			}
			if err := rejectWorkerRequest(stream, reqProto, &sendMu); err != nil {
				return time.Since(registeredAt), err
			}
		}
	}
}

// handleRequest dispatches a single incoming request to the best-matching
// handler and sends the response back over the gRPC stream.
func (h *RemoteHelper) handleRequest(
	stream pb.HarpService_ProxyClient,
	reqProto *pb.HTTPRequest,
	routeMap map[string]HelperRoute,
	sendMu *sync.Mutex,
	uploadManagers ...*uploadManager,
) {
	req, err := convertProtoToHTTPRequest(reqProto)
	if err != nil {
		log.Printf("RemoteHelper %s: error converting request: %v", h.Name, err)
		return
	}
	if reqProto.StreamingBody {
		if len(uploadManagers) == 0 {
			return
		}
		reader := uploadManagers[0].get(reqProto.RequestId)
		if reader == nil {
			return
		}
		reader.declareTrailers(reqProto.Trailers)
		req.Body, req.Trailer, req.ContentLength = reader, reader.trailers, reqProto.ContentLength
		if len(req.Trailer) > 0 {
			req.ContentLength = -1
		}
		req.GetBody = nil
		defer reader.Close()
	}
	ctx := propagation.TraceContext{}.Extract(stream.Context(), propagation.HeaderCarrier(req.Header))
	ctx, span := otel.Tracer("github.com/SimonWaldherr/HARP/harpserver").Start(ctx, "HARP "+req.Method, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attribute.String("http.request.method", req.Method)))
	defer span.End()
	req = req.WithContext(ctx)
	if span.SpanContext().IsValid() {
		propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(req.Header))
	}
	requestStart := time.Unix(0, reqProto.Timestamp)

	// Find the longest matching path prefix.
	var matched HelperRoute
	var hasRoute bool
	var bestLen int
	for path, route := range routeMap {
		if matchesRoutePrefix(req.URL.Path, path) && len(path) > bestLen {
			matched = route
			hasRoute = true
			bestLen = len(path)
		}
	}

	if hasRoute && matched.StreamHandler != nil {
		err := matched.StreamHandler(req, func(statusCode int, headers map[string]string, body string, end bool) error {
			if headers == nil {
				headers = make(map[string]string)
			}
			headers[pb.StreamHeader] = "1"
			headers[pb.StreamTypeHeader] = normalizeStreamType(matched.StreamType)
			if end {
				headers[pb.StreamEndHeader] = "1"
			}
			return h.sendResponse(stream, reqProto, requestStart, statusCode, headers, body, sendMu)
		})
		if err != nil {
			span.SetStatus(codes.Error, "stream handler error")
			log.Printf("RemoteHelper %s: stream handler error: %v", h.Name, err)
			_ = h.sendResponse(stream, reqProto, requestStart, http.StatusBadGateway, map[string]string{
				"Content-Type":     "text/plain",
				pb.StreamHeader:    "1",
				pb.StreamEndHeader: "1",
			}, "stream handler error: "+err.Error(), sendMu)
		}
		return
	}

	var statusCode int
	var headers map[string]string
	var body string
	if hasRoute && matched.Handler != nil {
		statusCode, headers, body = matched.Handler(req)
	} else {
		statusCode = http.StatusNotFound
		headers = map[string]string{"Content-Type": "text/plain"}
		body = "no handler registered for " + req.URL.Path
	}
	span.SetAttributes(attribute.Int("http.response.status_code", statusCode))
	if statusCode >= 500 {
		span.SetStatus(codes.Error, "backend handler error")
	}
	returnHeaders := headers
	if returnHeaders == nil {
		returnHeaders = make(map[string]string)
	}
	_ = h.sendResponse(stream, reqProto, requestStart, statusCode, returnHeaders, body, sendMu)
}

func (h *RemoteHelper) sendResponse(
	stream pb.HarpService_ProxyClient,
	reqProto *pb.HTTPRequest,
	requestStart time.Time,
	statusCode int,
	headers map[string]string,
	body string,
	sendMu *sync.Mutex,
) error {
	legacyBody := ""
	if utf8.ValidString(body) {
		legacyBody = body
	}
	respProto := &pb.HTTPResponse{
		Status:       int32(statusCode),
		Headers:      headers,
		HeaderValues: pb.HeaderValuesFromHTTP(pb.HTTPHeaderFromProto(headers, nil)),
		Body:         legacyBody,
		BodyBytes:    []byte(body),
		RequestId:    reqProto.RequestId,
		Timestamp:    time.Now().UnixNano(),
		Latency:      time.Since(requestStart).Nanoseconds(),
	}

	if sendMu != nil {
		sendMu.Lock()
		defer sendMu.Unlock()
	}
	if err := stream.Send(&pb.ClientMessage{
		Payload: &pb.ClientMessage_HttpResponse{HttpResponse: respProto},
	}); err != nil {
		log.Printf("RemoteHelper %s: error sending response: %v", h.Name, err)
		return err
	}
	return nil
}
