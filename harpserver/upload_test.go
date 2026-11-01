package harpserver

import (
	"context"
	"io"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func TestUploadReaderCreditAndCancellation(t *testing.T) {
	controls := make(chan *pb.HTTPUploadControl, 4)
	manager := newUploadManager(context.Background(), func(control *pb.HTTPUploadControl) error { controls <- control; return nil })
	reader := manager.register("one")
	read := make(chan error, 1)
	go func() { _, err := io.ReadAll(reader); read <- err }()
	if control := <-controls; control.RequestId != "one" || control.Cancel {
		t.Fatalf("bad credit: %v", control)
	}
	manager.deliver(&pb.HTTPUpload{RequestId: "one", Data: []byte("hello")})
	if control := <-controls; control.Cancel {
		t.Fatal("unexpected cancellation")
	}
	reader.stop()
	select {
	case err := <-read:
		if err == nil {
			t.Fatal("cancelled reader succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled reader remained blocked")
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if control := <-controls; !control.Cancel {
		t.Fatal("missing cancellation control")
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case control := <-controls:
		t.Fatalf("duplicate cancellation: %v", control)
	default:
	}
}

func TestUploadReaderRejectsOversizedFrame(t *testing.T) {
	credits := make(chan struct{}, 1)
	manager := newUploadManager(context.Background(), func(*pb.HTTPUploadControl) error { credits <- struct{}{}; return nil })
	reader := manager.register("one")
	result := make(chan error, 1)
	go func() { _, err := io.ReadAll(reader); result <- err }()
	<-credits
	manager.deliver(&pb.HTTPUpload{RequestId: "one", Data: make([]byte, (32<<10)+1)})
	if err := <-result; err == nil {
		t.Fatal("oversized frame accepted")
	}
	if _, err := reader.Read(make([]byte, 1)); err == nil {
		t.Fatal("subsequent read did not retain the frame error")
	}
	select {
	case <-credits:
		t.Fatal("subsequent read requested another frame")
	default:
	}
}
