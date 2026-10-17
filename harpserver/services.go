package harpserver

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

type EndpointState struct {
	Ready    bool
	Draining bool
}

// RegistrationOptions opts into acknowledged, leased services. State is sampled
// on each renewal; callbacks must be concurrency-safe and return promptly.
type RegistrationOptions struct {
	// Presence of DrainFile stops new requests at the next lease renewal.
	DrainFile        string               `json:"drainFile,omitempty"`
	LeaseSeconds     uint32               `json:"leaseSeconds,omitempty"`
	Weight           uint32               `json:"weight,omitempty"`
	MaxInflight      uint32               `json:"maxInflight,omitempty"`
	InitiallyUnready bool                 `json:"initiallyUnready,omitempty"`
	State            func() EndpointState `json:"-"`
}

func (o *RegistrationOptions) state() EndpointState {
	state := EndpointState{Ready: !o.InitiallyUnready}
	if o.State != nil {
		state = o.State()
	}
	if o.DrainFile != "" {
		_, err := os.Stat(o.DrainFile)
		state.Draining = state.Draining || !os.IsNotExist(err)
	}
	return state
}

func configureRegistration(reg *pb.Registration, o *RegistrationOptions) error {
	if o == nil {
		return nil
	}
	if o.Weight > 1000 || (o.LeaseSeconds != 0 && (o.LeaseSeconds < 3 || o.LeaseSeconds > 300)) {
		return fmt.Errorf("invalid registration weight or lease duration")
	}
	reg.ProtocolVersion = pb.ServiceProtocolVersion
	reg.Capabilities = pb.ServiceCapabilities()
	reg.LeaseSeconds = o.LeaseSeconds
	reg.Weight = o.Weight
	reg.MaxInflight = o.MaxInflight
	state := o.state()
	reg.InitiallyUnready = !state.Ready || state.Draining
	return nil
}

func negotiateServiceProtocol(stream pb.HarpService_ProxyClient) error {
	hello := &pb.ServiceHello{ProtocolVersion: pb.ServiceProtocolVersion, Capabilities: pb.ServiceCapabilities()}
	if err := stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_ServiceHello{ServiceHello: hello}}); err != nil {
		return err
	}
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	response := msg.GetServiceHello()
	if response == nil || response.ProtocolVersion != pb.ServiceProtocolVersion {
		return fmt.Errorf("proxy does not support service protocol v1")
	}
	for _, capability := range hello.Capabilities {
		if !slices.Contains(response.Capabilities, capability) {
			return fmt.Errorf("proxy does not support %s", capability)
		}
	}
	return nil
}

func validateServiceResult(result *pb.RegistrationResult, o *RegistrationOptions) error {
	if o == nil {
		return nil
	}
	if result == nil || result.ProtocolVersion != pb.ServiceProtocolVersion || result.LeaseId == "" || result.LeaseSeconds < 3 || result.LeaseSeconds > 300 {
		return fmt.Errorf("proxy did not negotiate service protocol v1")
	}
	for _, capability := range pb.ServiceCapabilities() {
		if !slices.Contains(result.Capabilities, capability) {
			return fmt.Errorf("proxy did not negotiate %s", capability)
		}
	}
	if len(result.Services) != len(result.Routes) {
		return fmt.Errorf("proxy returned incomplete service descriptors")
	}
	for _, service := range result.Services {
		if service == nil || service.Id == "" || service.Version != 1 || service.Mode != "http" || service.Route == nil {
			return fmt.Errorf("unsupported service descriptor")
		}
	}
	return nil
}

type leaseSession struct {
	id       string
	sequence atomic.Uint64
	waiting  atomic.Bool
	timeout  time.Duration
	watchdog *time.Timer
	stop     context.CancelFunc
}

func startLeaseSession(ctx context.Context, cancelStream context.CancelFunc, stream pb.HarpService_ProxyClient, mu *sync.Mutex, result *pb.RegistrationResult, o *RegistrationOptions) *leaseSession {
	if o == nil {
		return nil
	}
	ctx, stop := context.WithCancel(ctx)
	l := &leaseSession{id: result.LeaseId, timeout: time.Duration(result.LeaseSeconds) * time.Second, stop: stop}
	l.watchdog = time.AfterFunc(l.timeout, cancelStream)
	go func() {
		ticker := time.NewTicker(l.timeout / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !l.waiting.CompareAndSwap(false, true) {
					continue
				}
				sequence := l.sequence.Add(1)
				state := o.state()
				mu.Lock()
				err := stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_LeaseRenewal{LeaseRenewal: &pb.LeaseRenewal{LeaseId: l.id, Sequence: sequence, Ready: state.Ready, Draining: state.Draining}}})
				mu.Unlock()
				if err != nil {
					cancelStream()
					return
				}
			}
		}
	}()
	return l
}

func (l *leaseSession) close() {
	if l != nil {
		l.stop()
		l.watchdog.Stop()
	}
}

func (l *leaseSession) acknowledge(result *pb.LeaseResult) error {
	if l == nil || result.LeaseId != l.id || result.Sequence != l.sequence.Load() || !l.waiting.Load() {
		return fmt.Errorf("unexpected lease acknowledgement")
	}
	l.watchdog.Reset(l.timeout)
	l.waiting.Store(false)
	return nil
}
