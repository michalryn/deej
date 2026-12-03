package deej

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jacobsa/go-serial/serial"
	"go.uber.org/zap"

	"github.com/omriharel/deej/pkg/deej/util"
)

const (
	// how long to wait between attempts to connect to the board
	defaultRetryInterval = 2 * time.Second

	// how long to wait for the connection loop to exit when stopping
	stopTimeout = time.Second

	// raw value that counts as 100%. this is a bit lower than the actual maximum of 1023, since potentiometers
	// often stop just short of it
	fullVolumeRawValue = 1008

	// noise reduction level that lets volume move at 1% increments, meant for hardware with a clean signal
	noiseReductionMinimal = "minimal"

	// how far a raw value has to move to be considered when using minimal noise reduction (1% is about 10)
	minimalRawDifference = 4
)

// SerialIO provides a deej-aware abstraction layer to managing serial I/O
type SerialIO struct {
	deej   *Deej
	logger *zap.SugaredLogger

	// opens the serial port, replaceable for testing
	openPort      func(serial.OpenOptions) (io.ReadWriteCloser, error)
	retryInterval time.Duration

	// guards the connection state below
	lock        sync.Mutex
	connOptions serial.OpenOptions
	conn        io.ReadWriteCloser
	stopChannel chan struct{} // closed to stop the connection loop, nil when it isn't running
	doneChannel chan struct{} // closed by the connection loop once it has exited

	lastKnownNumSliders        int
	currentSliderPercentValues []float32
	currentSliderRawValues     []int // raw values that the above were last updated from

	sliderMoveConsumers []chan SliderMoveEvent
}

// SliderMoveEvent represents a single slider move captured by deej
type SliderMoveEvent struct {
	SliderID     int
	PercentValue float32
}

var expectedLinePattern = regexp.MustCompile(`^\d{1,4}(\|\d{1,4})*\r\n$`)

// NewSerialIO creates a SerialIO instance that uses the provided deej
// instance's connection info to establish communications with the arduino chip
func NewSerialIO(deej *Deej, logger *zap.SugaredLogger) (*SerialIO, error) {
	logger = logger.Named("serial")

	sio := &SerialIO{
		deej:                deej,
		logger:              logger,
		openPort:            serial.Open,
		retryInterval:       defaultRetryInterval,
		sliderMoveConsumers: []chan SliderMoveEvent{},
		connOptions: serial.OpenOptions{
			DataBits:        8,
			StopBits:        1,
			MinimumReadSize: 1,
		},
	}

	logger.Debug("Created serial i/o instance")

	// respond to config changes
	sio.setupOnConfigReload()

	return sio, nil
}

// Start begins maintaining a connection to our arduino chip in the background. If the board isn't
// available (or gets unplugged later on), it keeps trying to connect until Stop is called
func (sio *SerialIO) Start() error {
	sio.lock.Lock()
	defer sio.lock.Unlock()

	// don't allow multiple concurrent connections
	if sio.stopChannel != nil {
		sio.logger.Warn("Already started, can't start another connection without stopping first")
		return errors.New("serial: connection already active")
	}

	sio.connOptions.PortName = sio.deej.config.ConnectionInfo.COMPort
	sio.connOptions.BaudRate = uint(sio.deej.config.ConnectionInfo.BaudRate)

	sio.stopChannel = make(chan struct{})
	sio.doneChannel = make(chan struct{})

	go sio.maintainConnection(sio.connOptions, sio.stopChannel, sio.doneChannel)

	return nil
}

// Stop shuts down our serial connection, if one is active, and stops any attempts to establish one
func (sio *SerialIO) Stop() {
	sio.lock.Lock()

	if sio.stopChannel == nil {
		sio.lock.Unlock()
		sio.logger.Debug("Not currently started, nothing to stop")
		return
	}

	sio.logger.Debug("Shutting down serial connection")

	doneChannel := sio.doneChannel
	close(sio.stopChannel)
	sio.stopChannel = nil

	// closing the port also unblocks a pending read
	sio.closeConn()
	sio.lock.Unlock()

	select {
	case <-doneChannel:
	case <-time.After(stopTimeout):
		sio.logger.Warn("Timed out waiting for serial connection to shut down")
	}
}

// SubscribeToSliderMoveEvents returns an unbuffered channel that receives
// a sliderMoveEvent struct every time a slider moves
func (sio *SerialIO) SubscribeToSliderMoveEvents() chan SliderMoveEvent {
	ch := make(chan SliderMoveEvent, 32) // Add buffer
	sio.sliderMoveConsumers = append(sio.sliderMoveConsumers, ch)
	return ch
}

func (sio *SerialIO) setupOnConfigReload() {
	configReloadedChannel := sio.deej.config.SubscribeToChanges()

	const stopDelay = 50 * time.Millisecond

	go func() {
		for {
			select {
			case <-configReloadedChannel:

				// make any config reload unset our slider number to ensure process volumes are being re-set
				// (the next read line will emit SliderMoveEvent instances for all sliders)\
				// this needs to happen after a small delay, because the session map will also re-acquire sessions
				// whenever the config file is reloaded, and we don't want it to receive these move events while the map
				// is still cleared. this is kind of ugly, but shouldn't cause any issues
				go func() {
					<-time.After(stopDelay)
					sio.lastKnownNumSliders = 0
				}()

				// if connection params have changed, stop and start the connection
				sio.lock.Lock()
				paramsChanged := sio.deej.config.ConnectionInfo.COMPort != sio.connOptions.PortName ||
					uint(sio.deej.config.ConnectionInfo.BaudRate) != sio.connOptions.BaudRate
				sio.lock.Unlock()

				if paramsChanged {
					sio.logger.Info("Detected change in connection parameters, attempting to renew connection")
					sio.Stop()

					if err := sio.Start(); err != nil {
						sio.logger.Warnw("Failed to renew connection after parameter change", "error", err)
					}
				}
			}
		}
	}()
}

// closeConn closes the current connection, if there is one. The lock must be held when calling this
func (sio *SerialIO) closeConn() {
	if sio.conn == nil {
		return
	}

	if err := sio.conn.Close(); err != nil {
		sio.logger.Warnw("Failed to close serial connection", "error", err)
	} else {
		sio.logger.Debug("Serial connection closed")
	}

	sio.conn = nil
}

func (sio *SerialIO) handleLine(logger *zap.SugaredLogger, line string) {
	if !expectedLinePattern.MatchString(line) {
		return
	}

	line = strings.TrimSuffix(line, "\r\n")
	splitLine := strings.Split(line, "|")
	numSliders := len(splitLine)

	sio.updateSliderCount(logger, numSliders)
	moveEvents := sio.processSliderValues(logger, splitLine)
	sio.deliverMoveEvents(moveEvents)
}

func (sio *SerialIO) updateSliderCount(logger *zap.SugaredLogger, numSliders int) {
	if numSliders != sio.lastKnownNumSliders {
		logger.Infow("Detected sliders", "amount", numSliders)
		sio.lastKnownNumSliders = numSliders
		sio.currentSliderPercentValues = make([]float32, numSliders)
		sio.currentSliderRawValues = make([]int, numSliders)

		for idx := range sio.currentSliderPercentValues {
			sio.currentSliderPercentValues[idx] = -1.0
		}
	}
}

func (sio *SerialIO) processSliderValues(logger *zap.SugaredLogger, splitLine []string) []SliderMoveEvent {
	moveEvents := []SliderMoveEvent{}

	for sliderIdx, stringValue := range splitLine {
		number, _ := strconv.Atoi(stringValue)

		if sliderIdx == 0 && number > 1023 {
			logger.Debugw("Got malformed line from serial, ignoring", "line", strings.Join(splitLine, "|"))
			return moveEvents
		}

		normalizedScalar := sio.calculateNormalizedValue(number)

		if sio.sliderMoved(sliderIdx, number, normalizedScalar) {
			sio.currentSliderRawValues[sliderIdx] = number
			sio.currentSliderPercentValues[sliderIdx] = normalizedScalar
			moveEvents = append(moveEvents, SliderMoveEvent{
				SliderID:     sliderIdx,
				PercentValue: normalizedScalar,
			})

			if sio.deej.Verbose() {
				logger.Debugw("Slider moved", "event", moveEvents[len(moveEvents)-1])
			}
		}
	}

	return moveEvents
}

// sliderMoved determines whether a slider has actually moved, as opposed to its value changing due to noise
func (sio *SerialIO) sliderMoved(sliderIdx int, rawValue int, normalizedScalar float32) bool {
	current := sio.currentSliderPercentValues[sliderIdx]

	if sio.deej.config.NoiseReductionLevel != noiseReductionMinimal {
		return util.SignificantlyDifferent(current, normalizedScalar, sio.deej.config.NoiseReductionLevel)
	}

	if normalizedScalar == current {
		return false
	}

	// no known value yet, or the slider has reached the top
	if current < 0 || rawValue >= fullVolumeRawValue {
		return true
	}

	// comparing raw values (and not percents) keeps the volume from flickering between two adjacent percents
	difference := rawValue - sio.currentSliderRawValues[sliderIdx]
	return difference >= minimalRawDifference || difference <= -minimalRawDifference
}

func (sio *SerialIO) calculateNormalizedValue(rawValue int) float32 {
	dirtyFloat := float32(min(rawValue, fullVolumeRawValue)) / fullVolumeRawValue
	normalizedScalar := util.NormalizeScalar(dirtyFloat)

	if sio.deej.config.InvertSliders {
		normalizedScalar = 1 - normalizedScalar
	}

	return normalizedScalar
}

func (sio *SerialIO) deliverMoveEvents(moveEvents []SliderMoveEvent) {
	if len(moveEvents) > 0 {
		for _, consumer := range sio.sliderMoveConsumers {
			for _, moveEvent := range moveEvents {
				consumer <- moveEvent
			}
		}
	}
}

// maintainConnection connects to the board and reads from it, reconnecting whenever the connection
// can't be established or is lost. It returns once the stop channel is closed
func (sio *SerialIO) maintainConnection(options serial.OpenOptions, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)

	notified := false
	lastError := ""

	for {
		conn, err := sio.openPort(options)
		if err != nil {

			// we may be waiting for the board for days, so only log when something changes
			if err.Error() != lastError {
				sio.logger.Warnw("Failed to connect, will keep trying", "comPort", options.PortName, "error", err)
				lastError = err.Error()
			}

			if !notified {
				notified = true
				go sio.notifyConnectionFailure(options.PortName, err)
			}
		} else {
			sio.lock.Lock()

			// we might have been stopped while opening the port
			select {
			case <-stop:
				conn.Close()
				sio.lock.Unlock()
				return
			default:
			}

			sio.conn = conn
			sio.lock.Unlock()

			sio.logger.Infow("Connected", "comPort", options.PortName)
			notified = true
			lastError = ""

			// make sure that volumes are re-set according to the sliders' current positions
			sio.lastKnownNumSliders = 0

			err := sio.readLines(conn)

			select {
			case <-stop:
				return // Stop already closed the connection
			default:
			}

			sio.logger.Warnw("Connection lost, will try to reconnect", "comPort", options.PortName, "error", err)

			// the port can't be opened again for as long as we're holding on to it
			sio.lock.Lock()
			if sio.conn == conn {
				sio.closeConn()
			}
			sio.lock.Unlock()
		}

		select {
		case <-stop:
			return
		case <-time.After(sio.retryInterval):
		}
	}
}

// readLines handles incoming lines until reading from the connection fails
func (sio *SerialIO) readLines(conn io.Reader) error {
	connReader := bufio.NewReader(conn)

	for {
		line, err := connReader.ReadString('\n')
		if err != nil {
			return err
		}

		sio.handleLine(sio.logger, line)
	}
}

func (sio *SerialIO) notifyConnectionFailure(comPort string, err error) {
	message := "Make sure that your board is plugged in. deej will connect as soon as it's available."

	if errors.Is(err, os.ErrPermission) {
		message = "This serial port is busy, make sure to close any serial monitor or other deej instance."
	} else if errors.Is(err, os.ErrNotExist) {
		message = "Plug in your board and deej will connect automatically. If it's already plugged in, check the port in your configuration."
	}

	sio.deej.notifier.Notify(fmt.Sprintf("Can't connect to %s!", comPort), message)
}
