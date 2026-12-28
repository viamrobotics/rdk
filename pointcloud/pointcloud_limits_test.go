package pointcloud

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"go.viam.com/test"
)

// PCD spec requires SIZE to be 1, 2, 4, or 8. Anything else is malformed.
func TestPCDBadSizeFieldRejected(t *testing.T) {
	hdr := "VERSION .7\nFIELDS x y z\nSIZE 4 4 3\nTYPE F F F\nCOUNT 1 1 1\n" +
		"WIDTH 1\nHEIGHT 1\nVIEWPOINT 0 0 0 1 0 0 0\nPOINTS 1\nDATA binary\n"
	_, err := readPCD(strings.NewReader(hdr), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "SIZE")
}

func pcdHeaderText(width, height, points uint64, dataType string) string {
	return fmt.Sprintf(
		"VERSION .7\nFIELDS x y z\nSIZE 4 4 4\nTYPE F F F\nCOUNT 1 1 1\n"+
			"WIDTH %d\nHEIGHT %d\nVIEWPOINT 0 0 0 1 0 0 0\nPOINTS %d\nDATA %s\n",
		width, height, points, dataType,
	)
}

// Four tests below ensure that binary, ascii and compressed point cloud datas cannot
// declare huge sizes without the proper data length.

func TestPCDHugePointsTinyBody(t *testing.T) {
	hdr := pcdHeaderText(1<<20, 1, 1<<20, "binary")
	_, err := readPCD(strings.NewReader(hdr), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "body length mismatch")
}

func TestPCDASCIIHugePointsTinyBody(t *testing.T) {
	hdr := pcdHeaderText(1<<20, 1, 1<<20, "ascii")
	_, err := readPCD(strings.NewReader(hdr), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "line count mismatch")
}

func TestPCDCompressedHugePointsTinyBody(t *testing.T) {
	hdr := pcdHeaderText(1<<20, 1, 1<<20, "binary_compressed")
	var buf bytes.Buffer
	buf.WriteString(hdr)
	binary.Write(&buf, binary.LittleEndian, uint32(1))
	binary.Write(&buf, binary.LittleEndian, uint32(1))
	buf.WriteByte(0x00)

	_, err := readPCD(bytes.NewReader(buf.Bytes()), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
}

func TestPCDCompressedHugeUncompressedSize(t *testing.T) {
	hdr := pcdHeaderText(1, 1, 1, "binary_compressed")
	var buf bytes.Buffer
	buf.WriteString(hdr)
	binary.Write(&buf, binary.LittleEndian, uint32(10))
	binary.Write(&buf, binary.LittleEndian, uint32(0xFFFFFFFF))
	buf.Write(make([]byte, 10))

	_, err := readPCD(bytes.NewReader(buf.Bytes()), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "uncompressed size mismatch")
}

func TestPCDCompressedBodyLengthMismatch(t *testing.T) {
	hdr := pcdHeaderText(1, 1, 1, "binary_compressed")
	var buf bytes.Buffer
	buf.WriteString(hdr)
	binary.Write(&buf, binary.LittleEndian, uint32(0xFFFFFFFF))
	binary.Write(&buf, binary.LittleEndian, uint32(12))

	_, err := readPCD(bytes.NewReader(buf.Bytes()), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "body length mismatch")
}

func TestPCDCountZeroRejected(t *testing.T) {
	hdr := "VERSION .7\nFIELDS x y z\nSIZE 4 4 4\nTYPE F F F\nCOUNT 0 0 0\n" +
		"WIDTH 1\nHEIGHT 1048576\nVIEWPOINT 0 0 0 1 0 0 0\nPOINTS 1048576\nDATA binary\n"
	_, err := readPCD(strings.NewReader(hdr), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "only COUNT 1 is supported")
}

func TestPCDCountGreaterThanOneRejected(t *testing.T) {
	hdr := "VERSION .7\nFIELDS x y z\nSIZE 4 4 4\nTYPE F F F\nCOUNT 1 1 3\n" +
		"WIDTH 1\nHEIGHT 1\nVIEWPOINT 0 0 0 1 0 0 0\nPOINTS 1\nDATA binary\n"
	_, err := readPCD(strings.NewReader(hdr), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "only COUNT 1 is supported")
}

func TestPCDBinaryEOFNotSwallowed(t *testing.T) {
	hdr := pcdHeaderText(2, 1, 2, "binary")
	body := make([]byte, 11)
	_, err := readPCD(strings.NewReader(hdr+string(body)), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
}
