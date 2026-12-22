package web

import (
	"testing"

	"github.com/jhump/protoreflect/grpcreflect"
	camerapb "go.viam.com/api/component/camera/v1"
	streampb "go.viam.com/api/stream/v1"
	"go.viam.com/test"

	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/testutils/inject"
)

func TestRemoteTargetedBy(t *testing.T) {
	svcDesc, err := grpcreflect.LoadServiceDescriptor(&camerapb.CameraService_ServiceDesc)
	test.That(t, err, test.ShouldBeNil)
	r := &inject.Robot{
		ResourceRPCAPIsFunc: func() []resource.RPCAPI {
			return []resource.RPCAPI{{API: camera.API, Desc: svcDesc}}
		},
		RemoteBySimpleNameFunc: func(name string) (string, error) {
			if name == "cam" {
				return "remote1", nil
			}
			return "", nil
		},
	}
	svc := &webService{r: r}

	test.That(t, svc.remoteTargetedBy(getImages, &camerapb.GetImagesRequest{Name: "cam"}), test.ShouldEqual, "remote1")
	test.That(t, svc.remoteTargetedBy(getImages, &camerapb.GetImagesRequest{Name: "local-cam"}), test.ShouldEqual, "")
	test.That(t, svc.remoteTargetedBy(getImages, &camerapb.GetImagesRequest{}), test.ShouldEqual, "")

	// StreamService requests name a camera too, but are served by this machine, which then calls the
	// camera on its own behalf.
	test.That(t, svc.remoteTargetedBy(addStream, &streampb.AddStreamRequest{Name: "cam"}), test.ShouldEqual, "")
	test.That(t,
		svc.remoteTargetedBy("/proto.stream.v1.StreamService/GetStreamOptions", &streampb.GetStreamOptionsRequest{Name: "cam"}),
		test.ShouldEqual, "")
}
