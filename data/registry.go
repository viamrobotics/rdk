package data

import (
	"fmt"
	"maps"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/mongo"
	"google.golang.org/protobuf/types/known/anypb"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot/framesystem"
)

// CollectorConstructor contains a function for constructing an instance of a Collector.
type CollectorConstructor func(resource interface{}, params CollectorParams) (Collector, error)

// CaptureClock schedules a collector's readings on a clock other than the wall clock, such as
// a simulator's. It knows the rate its collector captures at.
type CaptureClock interface {
	// NewTicker returns a ticker for the collector's readings.
	NewTicker() CaptureTicker
}

// CaptureTicker tells one collector when its readings are due on a CaptureClock.
type CaptureTicker interface {
	// C delivers the clock's time each time a reading is due. That time is the reading's
	// timestamp.
	C() <-chan time.Time
	// Done reports that the reading for the last time received from C is finished, whether or
	// not it produced data. The clock may hold its source still until then.
	Done()
	// Stop ends the ticker. Nothing is delivered on C afterwards.
	Stop()
}

// CollectorParams contain the parameters needed to construct a Collector.
type CollectorParams struct {
	BufferSize int
	// CaptureClock, when set, decides when each reading is taken and what time it is stamped
	// with, in place of Clock, Interval and the capture function's own timestamps.
	CaptureClock    CaptureClock
	Clock           clock.Clock
	ComponentName   string
	ComponentType   string
	DataType        CaptureType
	FrameSystem     framesystem.Service
	Interval        time.Duration
	Logger          logging.Logger
	MethodName      string
	MethodParams    map[string]*anypb.Any
	MongoCollection *mongo.Collection
	QueueSize       int
	Target          CaptureBufferedWriter
}

// Validate validates that p contains all required parameters.
func (p CollectorParams) Validate() error {
	if p.Target == nil {
		return errors.New("missing required parameter target")
	}
	if p.Logger == nil {
		return errors.New("missing required parameter logger")
	}
	if p.ComponentName == "" {
		return errors.New("missing required parameter component name")
	}
	if p.DataType != CaptureTypeBinary && p.DataType != CaptureTypeTabular {
		return errors.New("invalid DataType")
	}
	return nil
}

// MethodMetadata contains the metadata identifying a component method that we are going to capture and collect.
type MethodMetadata struct {
	API        resource.API
	MethodName string
}

func (m MethodMetadata) String() string {
	return fmt.Sprintf("Api: %v, Method Name: %s", m.API, m.MethodName)
}

// collectorRegistry is accessed without locks. This is safe because all collectors are registered
// in package initialization functions. Those functions are executed in series.
var collectorRegistry = map[MethodMetadata]CollectorConstructor{}

// RegisterCollector registers a Collector to its corresponding MethodMetadata.
func RegisterCollector(method MethodMetadata, c CollectorConstructor) {
	_, old := collectorRegistry[method]
	if old {
		panic(errors.Errorf("trying to register two of the same method on the same component: "+
			"component %s, method %s", method.API, method.MethodName))
	}
	collectorRegistry[method] = c
}

// CollectorLookup looks up a Collector by the given MethodMetadata. nil is returned if
// there is None.
func CollectorLookup(method MethodMetadata) CollectorConstructor {
	return collectorRegistry[method]
}

// DumpRegisteredCollectors returns all registered collectores
// this is only intended for services/datamanager/builtin/builtin_test.go.
func DumpRegisteredCollectors() map[MethodMetadata]CollectorConstructor {
	return maps.Clone(collectorRegistry)
}
