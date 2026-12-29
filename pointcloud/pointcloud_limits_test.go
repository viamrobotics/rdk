package pointcloud

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"go.viam.com/test"
)

// The readers only decode 4-byte fields, so any other SIZE is rejected at parse time.
func TestPCDBadSizeFieldRejected(t *testing.T) {
	for _, sz := range []string{"1", "2", "3", "8"} {
		hdr := "VERSION .7\nFIELDS x y z\nSIZE 4 4 " + sz + "\nTYPE F F F\nCOUNT 1 1 1\n" +
			"WIDTH 1\nHEIGHT 1\nVIEWPOINT 0 0 0 1 0 0 0\nPOINTS 1\nDATA binary\n"
		_, err := readPCD(strings.NewReader(hdr), basicConfig)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldContainSubstring, "only SIZE 4 is supported")
	}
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

// A sender can pick WIDTH*HEIGHT*12 to match POINTS*stride and declare a matching
// uncompressedSize, satisfying the points*stride check. The expansion cap is what keeps
// a 1-byte compressed body from expanding to a many-megabyte allocation. Keeps points*12
// well under MaxInt32 so the existing overflow guard doesn't short-circuit the cap check
// on 32-bit builds.
func TestPCDCompressedExpansionCapped(t *testing.T) {
	const points uint64 = 1 << 20
	hdr := pcdHeaderText(points, 1, points, "binary_compressed")
	var buf bytes.Buffer
	buf.WriteString(hdr)
	binary.Write(&buf, binary.LittleEndian, uint32(1))
	binary.Write(&buf, binary.LittleEndian, uint32(points*12))
	buf.WriteByte(0x00)

	_, err := readPCD(bytes.NewReader(buf.Bytes()), basicConfig)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "LZF max expansion")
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
