package vision

import (
	"bytes"
	"context"
	"fmt"
	"image"

	"github.com/pkg/errors"
	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/service/vision/v1"
	"go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/trace"

	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/pointcloud"
	rprotoutils "go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/utils"
	"go.viam.com/rdk/vision"
	"go.viam.com/rdk/vision/classification"
	"go.viam.com/rdk/vision/detection3d"
	objdet "go.viam.com/rdk/vision/objectdetection"
	"go.viam.com/rdk/vision/viscapture"
)

// client implements VisionServiceClient.
type client struct {
	resource.Named
	resource.TriviallyReconfigurable
	resource.TriviallyCloseable
	name   string
	client pb.VisionServiceClient
	logger logging.Logger
}

// NewClientFromConn constructs a new Client from connection passed in.
func NewClientFromConn(
	ctx context.Context,
	conn rpc.ClientConn,
	remoteName string,
	name resource.Name,
	logger logging.Logger,
) (Service, error) {
	grpcClient := pb.NewVisionServiceClient(conn)
	c := &client{
		Named:  name.PrependRemote(remoteName).AsNamed(),
		name:   name.Name,
		client: grpcClient,
		logger: logger,
	}
	return c, nil
}

func (c *client) DetectionsFromCamera(
	ctx context.Context,
	cameraName string,
	extra map[string]interface{},
) ([]objdet.Detection, error) {
	ctx, span := trace.StartSpan(ctx, "service::vision::client::DetectionsFromCamera")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.GetDetectionsFromCamera(ctx, &pb.GetDetectionsFromCameraRequest{
		Name:       c.name,
		CameraName: cameraName,
		Extra:      ext,
	})
	if err != nil {
		return nil, err
	}
	return protoToDets(resp.Detections)
}

func (c *client) Detections(ctx context.Context, img *camera.NamedImage, extra map[string]interface{},
) ([]objdet.Detection, error) {
	ctx, span := trace.StartSpan(ctx, "service::vision::client::Detections")
	defer span.End()
	if img == nil {
		return nil, errors.New("nil image input to given client.Detections")
	}
	imgBytes, err := img.Bytes(ctx)
	if err != nil {
		return nil, err
	}
	bounds, err := img.Bounds()
	if err != nil {
		return nil, err
	}
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.GetDetections(ctx, &pb.GetDetectionsRequest{
		Name:     c.name,
		Image:    imgBytes,
		Width:    int64(bounds.Dx()),
		Height:   int64(bounds.Dy()),
		MimeType: img.MimeType(),
		Extra:    ext,
	})
	if err != nil {
		return nil, err
	}
	return protoToDets(resp.Detections)
}

func protoToDets(protoDets []*pb.Detection) ([]objdet.Detection, error) {
	detections := make([]objdet.Detection, 0, len(protoDets))
	for _, d := range protoDets {
		if d.XMin == nil || d.XMax == nil || d.YMin == nil || d.YMax == nil {
			return nil, fmt.Errorf("invalid detection %+v", d)
		}
		box := image.Rect(int(*d.XMin), int(*d.YMin), int(*d.XMax), int(*d.YMax))
		var det objdet.Detection
		if d.XMinNormalized != nil && d.XMaxNormalized != nil && d.YMinNormalized != nil && d.YMaxNormalized != nil {
			ibx := int(float64(*d.XMax) / *d.XMaxNormalized)
			iby := int(float64(*d.YMax) / *d.YMaxNormalized)
			det = objdet.NewDetection(image.Rect(0, 0, ibx, iby), box, d.Confidence, d.ClassName)
		} else {
			det = objdet.NewDetectionWithoutImgBounds(box, d.Confidence, d.ClassName)
		}
		detections = append(detections, det)
	}
	return detections, nil
}

func (c *client) ClassificationsFromCamera(
	ctx context.Context,
	cameraName string,
	n int,
	extra map[string]interface{},
) (classification.Classifications, error) {
	ctx, span := trace.StartSpan(ctx, "service::vision::client::ClassificationsFromCamera")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.GetClassificationsFromCamera(ctx, &pb.GetClassificationsFromCameraRequest{
		Name:       c.name,
		CameraName: cameraName,
		N:          int32(n),
		Extra:      ext,
	})
	if err != nil {
		return nil, err
	}
	return protoToClas(resp.Classifications), nil
}

func (c *client) Classifications(ctx context.Context, img *camera.NamedImage,
	n int, extra map[string]interface{},
) (classification.Classifications, error) {
	ctx, span := trace.StartSpan(ctx, "service::vision::client::Classifications")
	defer span.End()
	if img == nil {
		return nil, errors.New("nil image input to given client.Classifications")
	}
	imgBytes, err := img.Bytes(ctx)
	if err != nil {
		return nil, err
	}
	bounds, err := img.Bounds()
	if err != nil {
		return nil, err
	}
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.GetClassifications(ctx, &pb.GetClassificationsRequest{
		Name:     c.name,
		Image:    imgBytes,
		Width:    int32(bounds.Dx()),
		Height:   int32(bounds.Dy()),
		MimeType: img.MimeType(),
		N:        int32(n),
		Extra:    ext,
	})
	if err != nil {
		return nil, err
	}
	return protoToClas(resp.Classifications), nil
}

func protoToClas(protoClass []*pb.Classification) classification.Classifications {
	classifications := make([]classification.Classification, 0, len(protoClass))
	for _, c := range protoClass {
		classif := classification.NewClassification(c.Confidence, c.ClassName)
		classifications = append(classifications, classif)
	}
	return classifications
}

func (c *client) GetObjectPointClouds(
	ctx context.Context,
	cameraName string,
	extra map[string]interface{},
) ([]*vision.Object, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.GetObjectPointClouds(ctx, &pb.GetObjectPointCloudsRequest{
		Name:       c.name,
		CameraName: cameraName,
		MimeType:   utils.MimeTypePCD,
		Extra:      ext,
	})
	if err != nil {
		return nil, err
	}

	if resp.MimeType != utils.MimeTypePCD {
		return nil, fmt.Errorf("unknown pc mime type %s", resp.MimeType)
	}
	return protoToObjects(resp.Objects)
}

func protoToObjects(pco []*commonpb.PointCloudObject) ([]*vision.Object, error) {
	objects := make([]*vision.Object, len(pco))
	for i, o := range pco {
		pc, err := pointcloud.ReadPCD(bytes.NewReader(o.PointCloud), "")
		if err != nil {
			return nil, err
		}
		// Sets the label to the first non-empty label of any geometry; defaults to the empty string.
		label := func() string {
			for _, g := range o.Geometries.GetGeometries() {
				if g.GetLabel() != "" {
					return g.GetLabel()
				}
			}
			return ""
		}()
		if len(o.Geometries.Geometries) >= 1 {
			objects[i], err = vision.NewObjectWithLabel(pc, label, o.Geometries.GetGeometries()[0])
		} else {
			objects[i], err = vision.NewObjectWithLabel(pc, label, nil)
		}
		if err != nil {
			return nil, err
		}
	}
	return objects, nil
}

func (c *client) GetDetections3D(
	ctx context.Context,
	cameraName string,
	extra map[string]interface{},
) ([]*detection3d.Detection, error) {
	ctx, span := trace.StartSpan(ctx, "service::vision::client::GetDetections3D")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.GetDetections3D(ctx, &pb.GetDetections3DRequest{
		Name:       c.name,
		CameraName: cameraName,
		Extra:      ext,
	})
	if err != nil {
		return nil, err
	}
	return protoToDetections3D(resp.Detections_3D)
}

func protoToDetections3D(protoDets []*pb.Detection3D) ([]*detection3d.Detection, error) {
	detections := make([]*detection3d.Detection, 0, len(protoDets))
	for i, d := range protoDets {
		transforms, err := referenceframe.LinkInFramesFromTransformsProtobuf(d.Transforms)
		if err != nil {
			return nil, errors.Wrapf(err, "3D detection %d", i)
		}
		det := &detection3d.Detection{
			Transforms:      transforms,
			Classifications: protoToClas(d.Classifications),
		}
		if d.Metadata != nil {
			det.Metadata = d.Metadata.AsMap()
		}
		detections = append(detections, det)
	}
	return detections, nil
}

func (c *client) GetProperties(ctx context.Context, extra map[string]interface{}) (*Properties, error) {
	ctx, span := trace.StartSpan(ctx, "service::vision::client::GetProperties")
	defer span.End()

	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}

	resp, err := c.client.GetProperties(ctx, &pb.GetPropertiesRequest{
		Name:  c.name,
		Extra: ext,
	})
	if err != nil {
		return nil, err
	}

	return &Properties{
		ClassificationSupported: resp.ClassificationsSupported,
		DetectionSupported:      resp.DetectionsSupported,
		ObjectPCDsSupported:     resp.ObjectPointCloudsSupported,
		DefaultCamera:           resp.DefaultCamera,
		Detections3DSupported:   resp.Detections_3DSupported,
	}, nil
}

func (c *client) CaptureAllFromCamera(
	ctx context.Context,
	cameraName string,
	captureOptions viscapture.CaptureOptions,
	extra map[string]interface{},
) (viscapture.VisCapture, error) {
	ctx, span := trace.StartSpan(ctx, "service::vision::client::ClassificationsFromCamera")
	defer span.End()
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return viscapture.VisCapture{}, err
	}
	resp, err := c.client.CaptureAllFromCamera(ctx, &pb.CaptureAllFromCameraRequest{
		Name:                    c.name,
		CameraName:              cameraName,
		ReturnImage:             captureOptions.ReturnImage,
		ReturnDetections:        captureOptions.ReturnDetections,
		ReturnClassifications:   captureOptions.ReturnClassifications,
		ReturnObjectPointClouds: captureOptions.ReturnObject,
		ReturnDetections_3D:     captureOptions.ReturnDetections3D,
		Extra:                   ext,
	})
	if err != nil {
		return viscapture.VisCapture{}, err
	}

	dets, err := protoToDets(resp.Detections)
	if err != nil {
		return viscapture.VisCapture{}, err
	}

	class := protoToClas(resp.Classifications)

	objPCD, err := protoToObjects(resp.Objects)
	if err != nil {
		return viscapture.VisCapture{}, err
	}

	dets3D, err := protoToDetections3D(resp.Detections_3D)
	if err != nil {
		return viscapture.VisCapture{}, err
	}

	// resp.Image is unset when the server has no image to return (e.g. Python
	// modules when ReturnImage is false), so use the nil-safe getters.
	var img *camera.NamedImage
	if resp.GetImage().GetImage() != nil {
		namedImg, err := camera.NamedImageFromBytes(
			resp.Image.Image, resp.Image.GetSourceName(), resp.Image.GetMimeType(), data.Annotations{},
		)
		if err != nil {
			return viscapture.VisCapture{}, err
		}
		img = &namedImg
	}

	vcExtra := resp.Extra.AsMap()
	if len(vcExtra) == 0 {
		vcExtra = nil
	}

	capt := viscapture.VisCapture{
		Image:           img,
		Detections:      dets,
		Classifications: class,
		Objects:         objPCD,
		Detections3D:    dets3D,
		Extra:           vcExtra,
	}

	return capt, nil
}

func (c *client) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	ctx, span := trace.StartSpan(ctx, "service::vision::client::DoCommand")
	defer span.End()

	return rprotoutils.DoFromResourceClient(ctx, c.client, c.name, cmd)
}

func (c *client) Status(ctx context.Context) (map[string]interface{}, error) {
	return rprotoutils.GetStatusFromResourceClient(ctx, c.client, c.name)
}
