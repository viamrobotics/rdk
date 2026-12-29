//go:build !no_cgo

package camera_test

import (
	"context"
	"testing"
	"time"

	"github.com/pion/rtp"
	"go.viam.com/test"

	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/components/camera/fake"
	"go.viam.com/rdk/components/camera/rtppassthrough"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/gostream"
	"go.viam.com/rdk/gostream/codec/x264"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	robotimpl "go.viam.com/rdk/robot/impl"
	"go.viam.com/rdk/robot/web"
	weboptions "go.viam.com/rdk/robot/web/options"
	"go.viam.com/rdk/testutils"
	"go.viam.com/rdk/testutils/robottestutils"
)

func setupRealRobot(
	t *testing.T,
	robotConfig *config.Config,
	logger logging.Logger,
) (context.Context, robot.LocalRobot, string, web.Service) {
	t.Helper()

	ctx := context.Background()
	robot, err := robotimpl.RobotFromConfig(ctx, robotConfig, nil, logger)
	test.That(t, err, test.ShouldBeNil)

	// We initialize with a stream config such that the stream server is capable of creating video stream and
	// audio stream data.
	webSvc := web.New(robot, logger, web.WithStreamConfig(gostream.StreamConfig{
		VideoEncoderFactory: x264.NewEncoderFactory(),
	}))
	options, _, addr := robottestutils.CreateBaseOptionsAndListener(t)
	err = webSvc.Start(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	return ctx, robot, addr, webSvc
}

func setupRealRobotWithOptions(
	t *testing.T,
	robotConfig *config.Config,
	logger logging.Logger,
	options weboptions.Options,
) (context.Context, robot.LocalRobot, web.Service) {
	t.Helper()

	ctx := context.Background()
	robot, err := robotimpl.RobotFromConfig(ctx, robotConfig, nil, logger)
	test.That(t, err, test.ShouldBeNil)

	// We initialize with a stream config such that the stream server is capable of creating video stream and
	// audio stream data.
	webSvc := web.New(robot, logger, web.WithStreamConfig(gostream.StreamConfig{
		VideoEncoderFactory: x264.NewEncoderFactory(),
	}))
	err = webSvc.Start(ctx, options)
	test.That(t, err, test.ShouldBeNil)

	return ctx, robot, webSvc
}

var (
	Green   = "\033[32m"
	Red     = "\033[31m"
	Magenta = "\033[35m"
	Cyan    = "\033[36m"
	Yellow  = "\033[33m"
	Reset   = "\033[0m"
)

func TestMultiplexOverRemoteConnection(t *testing.T) {
	logger := logging.NewTestLogger(t).Sublogger(t.Name())

	remoteCfg := &config.Config{Components: []resource.Config{
		{
			Name:  "rtpPassthroughCamera",
			API:   resource.NewAPI("rdk", "component", "camera"),
			Model: resource.DefaultModelFamily.WithModel("fake"),
			ConvertedAttributes: &fake.Config{
				RTPPassthrough: true,
			},
		},
	}}

	// Create a robot with a single fake camera.
	remoteCtx, remoteRobot, addr, remoteWebSvc := setupRealRobot(t, remoteCfg, logger.Sublogger("remote"))
	defer remoteRobot.Close(remoteCtx)
	defer remoteWebSvc.Close(remoteCtx)

	mainCfg := &config.Config{Remotes: []config.Remote{
		{
			Name:     "remote",
			Address:  addr,
			Insecure: true,
		},
	}}
	mainCtx, mainRobot, _, mainWebSvc := setupRealRobot(t, mainCfg, logger.Sublogger("main"))
	logger.Info("robot setup")
	defer mainRobot.Close(mainCtx)
	defer mainWebSvc.Close(mainCtx)

	cameraClient, err := camera.FromProvider(mainRobot, "remote:rtpPassthroughCamera")
	test.That(t, err, test.ShouldBeNil)

	image, _, err := cameraClient.Images(mainCtx, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, image, test.ShouldNotBeNil)
	logger.Info("got images")

	recvPktsCtx, recvPktsFn := context.WithCancel(context.Background())
	sub, err := cameraClient.(rtppassthrough.Source).SubscribeRTP(mainCtx, 2, func(pkts []*rtp.Packet) {
		recvPktsFn()
	})
	test.That(t, err, test.ShouldBeNil)
	<-recvPktsCtx.Done()
	logger.Info("got packets")

	err = cameraClient.(rtppassthrough.Source).Unsubscribe(mainCtx, sub.ID)
	test.That(t, err, test.ShouldBeNil)
	logger.Info("unsubscribe")
}

func TestMultiplexOverMultiHopRemoteConnection(t *testing.T) {
	logger := logging.NewTestLogger(t).Sublogger(t.Name())

	remoteCfg2 := &config.Config{
		Network: config.NetworkConfig{NetworkConfigData: config.NetworkConfigData{Sessions: config.SessionsConfig{HeartbeatWindow: time.Hour}}},
		Components: []resource.Config{
			{
				Name:  "rtpPassthroughCamera",
				API:   resource.NewAPI("rdk", "component", "camera"),
				Model: resource.DefaultModelFamily.WithModel("fake"),
				ConvertedAttributes: &fake.Config{
					RTPPassthrough: true,
				},
			},
		},
	}

	// Create a robot with a single fake camera.
	remote2Ctx, remoteRobot2, addr2, remoteWebSvc2 := setupRealRobot(t, remoteCfg2, logger.Sublogger("remote-2"))
	defer remoteRobot2.Close(remote2Ctx)
	defer remoteWebSvc2.Close(remote2Ctx)

	remoteCfg1 := &config.Config{
		Network: config.NetworkConfig{NetworkConfigData: config.NetworkConfigData{Sessions: config.SessionsConfig{HeartbeatWindow: time.Hour}}},
		Remotes: []config.Remote{
			{
				Name:     "remote-2",
				Address:  addr2,
				Insecure: true,
			},
		},
	}

	remote1Ctx, remoteRobot1, addr1, remoteWebSvc1 := setupRealRobot(t, remoteCfg1, logger.Sublogger("remote-1"))
	defer remoteRobot1.Close(remote1Ctx)
	defer remoteWebSvc1.Close(remote1Ctx)

	mainCfg := &config.Config{
		Network: config.NetworkConfig{NetworkConfigData: config.NetworkConfigData{Sessions: config.SessionsConfig{HeartbeatWindow: time.Hour}}},
		Remotes: []config.Remote{
			{
				Name:     "remote-1",
				Address:  addr1,
				Insecure: true,
			},
		},
	}

	mainCtx, mainRobot, _, mainWebSvc := setupRealRobot(t, mainCfg, logger.Sublogger("main"))
	defer mainRobot.Close(mainCtx)
	defer mainWebSvc.Close(mainCtx)

	cameraClient, err := camera.FromProvider(mainRobot, "rtpPassthroughCamera")
	test.That(t, err, test.ShouldBeNil)

	image, _, err := cameraClient.Images(mainCtx, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, image, test.ShouldNotBeNil)
	logger.Info("got images")

	time.Sleep(time.Second)

	recvPktsCtx, recvPktsFn := context.WithCancel(context.Background())
	sub, err := cameraClient.(rtppassthrough.Source).SubscribeRTP(mainCtx, 512, func(pkts []*rtp.Packet) {
		recvPktsFn()
	})
	test.That(t, err, test.ShouldBeNil)
	<-recvPktsCtx.Done()
	logger.Info("got packets")

	test.That(t, cameraClient.(rtppassthrough.Source).Unsubscribe(mainCtx, sub.ID), test.ShouldBeNil)
}

// NOTE: These tests fail when this condition occurs:
//
//	logger.go:130: 2024-06-17T16:56:14.097-0400 DEBUG   TestGrandRemoteRebooting.remote-1.rdk:remote:/remote-2.webrtc   rpc/wrtc_client_channel.go:299  no stream for id; discarding    {"ch": 0, "id": 11}
//
// https://github.com/viamrobotics/goutils/blob/main/rpc/wrtc_client_channel.go#L299
//
// go test -race -v -run=TestWhyMustTimeoutOnReadRTP -timeout 10s
// TestWhyMustTimeoutOnReadRTP shows that if we don't timeout on ReadRTP (and also don't call RemoveStream) on close
// calling Close() on main's camera client blocks forever if there is a live SubscribeRTP subscription with a remote
// due to the fact that the TrackRemote.ReadRTP method blocking forever.
//
//nolint:lll
func TestWhyMustTimeoutOnReadRTP(t *testing.T) {
	logger := logging.NewTestLogger(t).Sublogger(t.Name())

	remoteCfg2 := &config.Config{
		Network: config.NetworkConfig{NetworkConfigData: config.NetworkConfigData{Sessions: config.SessionsConfig{HeartbeatWindow: time.Hour}}},
		Components: []resource.Config{
			{
				Name:  "rtpPassthroughCamera",
				API:   resource.NewAPI("rdk", "component", "camera"),
				Model: resource.DefaultModelFamily.WithModel("fake"),
				ConvertedAttributes: &fake.Config{
					RTPPassthrough: true,
				},
			},
		},
	}
	// Create a robot with a single fake camera.
	remote2Ctx, remoteRobot2, addr2, remoteWebSvc2 := setupRealRobot(t, remoteCfg2, logger.Sublogger("remote-2"))
	defer remoteRobot2.Close(remote2Ctx)
	defer remoteWebSvc2.Close(remote2Ctx)

	remoteCfg1 := &config.Config{
		Network: config.NetworkConfig{NetworkConfigData: config.NetworkConfigData{Sessions: config.SessionsConfig{HeartbeatWindow: time.Hour}}},
		Remotes: []config.Remote{
			{
				Name:     "remote-2",
				Address:  addr2,
				Insecure: true,
			},
		},
	}

	remote1Ctx, remoteRobot1, addr1, remoteWebSvc1 := setupRealRobot(t, remoteCfg1, logger.Sublogger("remote-1"))
	defer remoteRobot1.Close(remote1Ctx)
	defer remoteWebSvc1.Close(remote1Ctx)

	mainCfg := &config.Config{
		Network: config.NetworkConfig{NetworkConfigData: config.NetworkConfigData{Sessions: config.SessionsConfig{HeartbeatWindow: time.Hour}}},
		Remotes: []config.Remote{
			{
				Name:     "remote-1",
				Address:  addr1,
				Insecure: true,
			},
		},
	}

	mainCtx, mainRobot, _, mainWebSvc := setupRealRobot(t, mainCfg, logger.Sublogger("main"))
	logger.Info("robot setup")
	defer mainRobot.Close(mainCtx)
	defer mainWebSvc.Close(mainCtx)

	cameraClient, err := camera.FromProvider(mainRobot, "rtpPassthroughCamera")
	test.That(t, err, test.ShouldBeNil)

	image, _, err := cameraClient.Images(mainCtx, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, image, test.ShouldNotBeNil)
	logger.Info("got images")

	logger.Infof("calling SubscribeRTP on %T, %p", cameraClient, cameraClient)
	time.Sleep(time.Second)

	pktsChan := make(chan []*rtp.Packet)
	recvPktsCtx, recvPktsFn := context.WithCancel(context.Background())
	sub, err := cameraClient.(rtppassthrough.Source).SubscribeRTP(mainCtx, 512, func(pkts []*rtp.Packet) {
		// first packet
		recvPktsFn()
		// at some point packets are no longer published
		select {
		case pktsChan <- pkts:
		default:
		}
	})
	test.That(t, err, test.ShouldBeNil)
	<-recvPktsCtx.Done()
	logger.Info("got packets")

	logger.Info("calling close")
	// Web service before robot: matches real viam-server shutdown; prevents remote-1 misreading an empty resource list as removal.
	test.That(t, remoteWebSvc2.Close(context.Background()), test.ShouldBeNil)
	test.That(t, remoteRobot2.Close(context.Background()), test.ShouldBeNil)
	logger.Info("close called")

	logger.Info("waiting for SubscribeRTP to stop receiving packets")

	timeoutCtx, timeoutFn := context.WithTimeout(context.Background(), time.Second)
	defer timeoutFn()

	var (
		pktTimeoutCtx context.Context
		pktTimeoutFn  context.CancelFunc
	)

	// Once we have not received packets for half a second we can assume that no more packets will be published
	// by the first instance of remote2
Loop:
	for {
		if pktTimeoutFn != nil {
			pktTimeoutFn()
		}
		pktTimeout := time.Millisecond * 500
		pktTimeoutCtx, pktTimeoutFn = context.WithTimeout(context.Background(), pktTimeout)
		select {
		case <-pktsChan:
			continue
		case <-pktTimeoutCtx.Done():
			logger.Infof("it has been at least %s since SubscribeRTP has received a packet", pktTimeout)
			pktTimeoutFn()
			// https://go.dev/ref/spec#Break_statements
			// The 'Loop' label is needed so that we break out of the loop
			// rather than out of the select statement
			break Loop
		case <-timeoutCtx.Done():
			// Failure case. The following assertion always fails. We use this to get a failure line
			// number + error message.
			test.That(t, true, test.ShouldEqual, "timed out waiting for SubscribeRTP packets to drain")
		}
	}

	logger.Info("sleeping")
	time.Sleep(time.Second)

	// sub should still be alive
	test.That(t, sub.Terminated.Err(), test.ShouldBeNil)
}

// Notes:
// - Ideally, we'd lower robot client reconnect timers down from 10 seconds.
// - We need to force robot client webrtc connections
// - WebRTC connections need to disable SRTP replay protection
//
// This tests the following scenario:
//  1. main-part (main) -> remote-part-1 (r1) -> remote-part-2 (r2) where r2 has a camera
//  2. the client in the main part makes an AddStream(r1:r2:rtpPassthroughCamera) request, starting a
//     webrtc video track to be streamed from r2 -> r1 -> main -> client
//  3. r2 reboots
//  4. expect that r1 & main stop getting packets
//  5. when the new instance of r2 comes back online main gets new rtp packets from it's track with
//     r1.
func TestGrandRemoteRebooting(t *testing.T) {
	logger := logging.NewTestLogger(t).Sublogger(t.Name())

	remoteCfg2 := &config.Config{
		Components: []resource.Config{
			{
				Name:  "rtpPassthroughCamera",
				API:   resource.NewAPI("rdk", "component", "camera"),
				Model: resource.DefaultModelFamily.WithModel("fake"),
				ConvertedAttributes: &fake.Config{
					RTPPassthrough: true,
				},
			},
		},
	}

	// Create a robot with a single fake camera. remote-2 is shut down and brought back up on
	// the same address later in this test. Hold its port so that it stays bound while remote-2
	// is down: the port is an OS assigned ephemeral one, so otherwise anything else on the
	// machine (another test binary reserving a random listener, an outgoing connection) can
	// claim it in the meantime and binding it again fails with "address already in use".
	options2, lis2, addr2 := robottestutils.CreateBaseOptionsAndListener(t)
	hold2 := testutils.HoldPort(t, lis2)
	options2.Network.Listener = hold2
	remote2Ctx, remoteRobot2, remoteWebSvc2 := setupRealRobotWithOptions(t, remoteCfg2, logger.Sublogger("remote-2"), options2)

	remoteCfg1 := &config.Config{
		Remotes: []config.Remote{
			{
				Name:     "remote-2",
				Address:  addr2,
				Insecure: true,
				// While the camera stream is in RTP passthrough remote-1 sends remote-2 no
				// requests, and a dead WebRTC track only times out its reads, so this poll is
				// the only thing that notices remote-2 rebooted. Its phase relative to the
				// reboot is arbitrary, so at the 10s default it can eat half of the 20s this
				// test allows for packets to resume, leaving the rest for the reconnect and
				// the stream restart.
				ConnectionCheckInterval: time.Second,
			},
		},
	}

	remote1Ctx, remoteRobot1, addr1, remoteWebSvc1 := setupRealRobot(t, remoteCfg1, logger.Sublogger("remote-1"))
	defer remoteRobot1.Close(remote1Ctx)
	defer remoteWebSvc1.Close(remote1Ctx)

	mainCfg := &config.Config{
		Remotes: []config.Remote{
			{
				Name:     "remote-1",
				Address:  addr1,
				Insecure: true,
			},
		},
	}

	mainCtx, mainRobot, _, mainWebSvc := setupRealRobot(t, mainCfg, logger.Sublogger("main"))
	logger.Info("robot setup")
	defer mainRobot.Close(mainCtx)
	defer mainWebSvc.Close(mainCtx)

	mainCameraClient, err := camera.FromProvider(mainRobot, "rtpPassthroughCamera")
	test.That(t, err, test.ShouldBeNil)

	image, _, err := mainCameraClient.Images(mainCtx, nil, nil)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, image, test.ShouldNotBeNil)
	logger.Info("got images")

	logger.Infof("calling SubscribeRTP on %T, %p", mainCameraClient, mainCameraClient)
	time.Sleep(time.Second)

	pktsChan := make(chan []*rtp.Packet, 10)
	recvPktsCtx, recvPktsFn := context.WithCancel(context.Background())
	testDone := make(chan struct{})
	defer close(testDone)
	sub, err := mainCameraClient.(rtppassthrough.Source).SubscribeRTP(mainCtx, 512, func(pkts []*rtp.Packet) {
		// first packet
		recvPktsFn()
		// at some point packets are no longer published
		lastPkt := pkts[len(pkts)-1]
		logger.Info("Pushing packets:", len(pkts), "TS:", lastPkt.Timestamp)
		select {
		case <-testDone:
		case pktsChan <- pkts:
		}
		logger.Info("Pkt pushed. TS:", lastPkt.Timestamp)
	})
	test.That(t, err, test.ShouldBeNil)
	<-recvPktsCtx.Done()
	logger.Info("got packets")

	logger.Info("calling close")
	// Web service before robot; see TestWhyMustTimeoutOnReadRTP for why order matters.
	test.That(t, remoteWebSvc2.Close(remote2Ctx), test.ShouldBeNil)
	test.That(t, remoteRobot2.Close(remote2Ctx), test.ShouldBeNil)
	logger.Info("close called")

	logger.Info("waiting for SubscribeRTP to stop receiving packets")

	timeoutCtx, timeoutFn := context.WithTimeout(context.Background(), time.Second)
	defer timeoutFn()

	var (
		pktTimeoutCtx context.Context
		pktTimeoutFn  context.CancelFunc
	)

	// Once we have not received packets for half a second we can assume that no more packets will be published
	// by the first instance of remote2
Loop:
	for {
		if pktTimeoutFn != nil {
			pktTimeoutFn()
		}
		pktTimeout := time.Millisecond * 500
		pktTimeoutCtx, pktTimeoutFn = context.WithTimeout(context.Background(), pktTimeout)
		select {
		case pkts := <-pktsChan:
			lastPkt := pkts[len(pkts)-1]
			logger.Infof("First RTP packet received. TS: %v", lastPkt.Timestamp)
			continue
		case <-pktTimeoutCtx.Done():
			logger.Infow("SubscribeRTP timed out waiting for a packet. The remote is offline.", "pktTimeout", pktTimeout)
			pktTimeoutFn()
			// https://go.dev/ref/spec#Break_statements
			// The 'Loop' label is needed so that we break out of the loop
			// rather than out of the select statement
			break Loop
		case <-timeoutCtx.Done():
			// Failure case. The following assertion always fails. We use this to get a failure line
			// number + error message.
			test.That(t, true, test.ShouldEqual, "timed out waiting for SubscribeRTP packets to drain")
		}
	}

	// sub should still be alive
	test.That(t, sub.Terminated.Err(), test.ShouldBeNil)

	// I'm trying to get the remote-2 to come back online at the same address under the hopes that remote-1 will
	// treat it the same as it would if a real robot crasehed & came back online without changing its name.
	// The expectation is that SubscribeRTP should start receiving packets from remote-1 when remote-1 starts
	// receiving packets from the new remote-2
	// It is not working as remote 1 never detects remote 2 & as a result main calls Close() on it's client with
	// remote-1 which can be detectd
	// by the fact that sub.Terminated.Done() is always the path this test goes down

	// Re-arm the held listener so the second instance of remote-2 serves on the very same
	// socket the first instance used. The port was never released, so there was no window for
	// something else to claim it.
	hold2.Rearm(t)

	logger.Infof("setting up new robot at address %s", addr2)

	remote2CtxSecond, remoteRobot2Second, remoteWebSvc2Second := setupRealRobotWithOptions(
		t,
		remoteCfg2,
		logger.Sublogger("remote-2SecondInstance"),
		options2,
	)
	defer remoteRobot2Second.Close(remote2CtxSecond)
	defer remoteWebSvc2Second.Close(remote2CtxSecond)
	sndPktTimeoutCtx, sndPktTimeoutFn := context.WithTimeout(context.Background(), time.Second*20)
	defer sndPktTimeoutFn()
	testPassed := false
	for !testPassed {
		select {
		case <-sub.Terminated.Done():
			// Failure case. The following assertion always fails. We use this to get a failure line
			// number + error message.
			test.That(t, true, test.ShouldEqual, "main's sub terminated due to close")
		case pkts := <-pktsChan:
			lastPkt := pkts[len(pkts)-1]
			logger.Infof("Test finale RTP packet received. TS: %v", lastPkt.Timestamp)
			// Right now we never go down this path as the test is not able to get remote1 to reconnect to the new remote 2
			logger.Info("SubscribeRTP got packets")
			testPassed = true
		case <-sndPktTimeoutCtx.Done():
			// Failure case. The following assertion always fails. We use this to get a failure line
			// number + error message.
			test.That(t, true, test.ShouldEqual, "timed out waiting for SubscribeRTP to receive packets")
		case <-time.After(time.Second):
			logger.Info("still waiting for RTP packets")
		}
	}
}
