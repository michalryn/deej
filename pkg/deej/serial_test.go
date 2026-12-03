package deej

import (
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jacobsa/go-serial/serial"
	"go.uber.org/zap"
)

type fakeNotifier struct {
	notifications chan string
}

func (n *fakeNotifier) Notify(title string, message string) {
	n.notifications <- title
}

func newTestSerialIO(t *testing.T) (*SerialIO, *fakeNotifier) {
	t.Helper()

	notifier := &fakeNotifier{notifications: make(chan string, 100)}

	config := &CanonicalConfig{}
	config.ConnectionInfo.COMPort = "COM250" // doesn't exist
	config.ConnectionInfo.BaudRate = 9600

	d := &Deej{config: config, notifier: notifier}

	sio, err := NewSerialIO(d, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("create SerialIO: %v", err)
	}

	return sio, notifier
}

func requireStops(t *testing.T, sio *SerialIO) {
	t.Helper()

	stopped := make(chan struct{})
	go func() {
		sio.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop() blocked")
	}
}

// deej used to hang forever on exit if the board was never connected
func TestStopReturnsWhenNeverConnected(t *testing.T) {
	sio, _ := newTestSerialIO(t)

	go sio.Start()
	time.Sleep(100 * time.Millisecond)

	requireStops(t, sio)
}

func newPipe() (*io.PipeWriter, *fakePort) {
	r, w := io.Pipe()
	return w, &fakePort{PipeReader: r, closed: make(chan struct{})}
}

type fakePort struct {
	*io.PipeReader
	once   sync.Once
	closed chan struct{}
}

func (p *fakePort) Write(b []byte) (int, error) { return len(b), nil }

func (p *fakePort) Close() error {
	p.once.Do(func() { close(p.closed) })
	return p.PipeReader.Close()
}

func requireEvent(t *testing.T, events chan SliderMoveEvent) {
	t.Helper()

	select {
	case <-events:
	case <-time.After(2 * time.Second):
		t.Fatal("no slider event received")
	}
}

func TestConnectsWhenBoardIsPluggedInLate(t *testing.T) {
	sio, notifier := newTestSerialIO(t)
	sio.retryInterval = time.Millisecond
	events := sio.SubscribeToSliderMoveEvents()

	board, port := newPipe()
	attempts := 0
	sio.openPort = func(serial.OpenOptions) (io.ReadWriteCloser, error) {
		attempts++
		if attempts <= 50 {
			return nil, os.ErrNotExist
		}
		return port, nil
	}

	if err := sio.Start(); err != nil {
		t.Fatal(err)
	}

	go board.Write([]byte("512\r\n"))
	requireEvent(t, events)
	requireStops(t, sio)

	if count := len(notifier.notifications); count != 1 {
		t.Errorf("expected a single notification, got %d", count)
	}
}

func TestReconnectsAfterUnplugging(t *testing.T) {
	sio, _ := newTestSerialIO(t)
	sio.retryInterval = time.Millisecond
	events := sio.SubscribeToSliderMoveEvents()

	board1, port1 := newPipe()
	board2, port2 := newPipe()
	attempts := 0
	sio.openPort = func(serial.OpenOptions) (io.ReadWriteCloser, error) {
		attempts++
		if attempts == 1 {
			return port1, nil
		}

		// just like a real port, it can't be opened again until it's been closed
		select {
		case <-port1.closed:
			return port2, nil
		default:
			return nil, os.ErrPermission
		}
	}

	if err := sio.Start(); err != nil {
		t.Fatal(err)
	}

	go board1.Write([]byte("512\r\n"))
	requireEvent(t, events)

	board1.CloseWithError(errors.New("device unplugged"))

	// same slider position, but volumes should still be re-set
	go board2.Write([]byte("512\r\n"))
	requireEvent(t, events)
	requireStops(t, sio)
}

func TestStopAndRestartWhileBoardIsSilent(t *testing.T) {
	sio, _ := newTestSerialIO(t)
	opened := make(chan struct{}, 2)
	sio.openPort = func(serial.OpenOptions) (io.ReadWriteCloser, error) {
		_, port := newPipe()
		opened <- struct{}{}
		return port, nil
	}

	for i := 0; i < 2; i++ {
		if err := sio.Start(); err != nil {
			t.Fatal(err)
		}
		<-opened
		requireStops(t, sio)
	}

	requireStops(t, sio) // stopping twice is harmless
}
