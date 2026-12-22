package gnsssync

import (
	"archive/zip"
	"bytes"
	"testing"
	"time"
)

func TestParseDateAndDayRelDir(t *testing.T) {
	day, err := ParseDate("2026-12-02")
	if err != nil {
		t.Fatalf("ParseDate failed: %v", err)
	}
	if got, want := DayRelDir(day), "RefData.26/Month.Dec/Day.02"; got != want {
		t.Fatalf("DayRelDir = %q, want %q", got, want)
	}

	jan, err := ParseDate("2026-01-09")
	if err != nil {
		t.Fatalf("ParseDate failed: %v", err)
	}
	if got, want := DayRelDir(jan), "RefData.26/Month.Jan/Day.09"; got != want {
		t.Fatalf("DayRelDir = %q, want %q", got, want)
	}

	for _, bad := range []string{"", "2026-1-2", "2026-13-01", "2026-02-30", "2026/12/02"} {
		if _, err := ParseDate(bad); err == nil {
			t.Errorf("ParseDate(%q) unexpectedly succeeded", bad)
		}
	}

	// Ensure non-UTC times normalize to UTC.
	cst := time.FixedZone("CST", 8*3600)
	localTime := time.Date(2026, 12, 3, 2, 0, 0, 0, cst) // 2026-12-02 18:00 UTC
	if got, want := DayRelDir(localTime), "RefData.26/Month.Dec/Day.02"; got != want {
		t.Fatalf("DayRelDir(CST) = %q, want %q", got, want)
	}
}

func TestValidateFilename(t *testing.T) {
	valid := []string{
		"NG01202612021400A.T04",
		"NG01202612021400A.zip",
		"PT03202612021400A.T04",
		"6249R40098202612021500.T02",
		"sample.T01",
	}
	for _, name := range valid {
		if err := ValidateFilename(name); err != nil {
			t.Errorf("ValidateFilename(%q) failed: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"NG01202612021500A.T0C",
		"NG01202612021500A.T0B",
		"NG01202612021500A.T0A",
		".hidden.T04",
		"../NG01202612021400A.T04",
		"a/b.T04",
		`a\b.T04`,
		"NG01..2026.T04",
		"file.tmp",
		"file.t04",
		"file name.T04",
	}
	for _, name := range invalid {
		if err := ValidateFilename(name); err == nil {
			t.Errorf("ValidateFilename(%q) unexpectedly succeeded", name)
		}
	}
}

func TestValidateStationDir(t *testing.T) {
	for _, ok := range []string{"Lagos", "SantaMaria", "Raivavae", "station_1", "site-01"} {
		if err := ValidateStationDir(ok); err != nil {
			t.Errorf("ValidateStationDir(%q) failed: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "..", ".hidden", "a/b", `a\b`, "a b"} {
		if err := ValidateStationDir(bad); err == nil {
			t.Errorf("ValidateStationDir(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestValidateSHA256Hex(t *testing.T) {
	good := "e107cfd052cc3ce195febc64ba75117175fbaca010dfe601b9b91d55ec394c93"
	if err := ValidateSHA256Hex(good); err != nil {
		t.Fatalf("ValidateSHA256Hex(good) failed: %v", err)
	}
	for _, bad := range []string{
		"",
		"E107CFD052CC3CE195FEBC64BA75117175FBACA010DFE601B9B91D55EC394C93",
		"e107cfd",
		"g107cfd052cc3ce195febc64ba75117175fbaca010dfe601b9b91d55ec394c93",
	} {
		if err := ValidateSHA256Hex(bad); err == nil {
			t.Errorf("ValidateSHA256Hex(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestValidateZipReader(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("IGS000USA_R_20263361400_01H_30S_MO.rnx")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("RINEX 3.04 TEST PAYLOAD")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	goodZip := buf.Bytes()

	if err := ValidateZipReader(bytes.NewReader(goodZip), int64(len(goodZip))); err != nil {
		t.Fatalf("ValidateZipReader(good) failed: %v", err)
	}

	// Truncated ZIP must fail.
	trunc := goodZip[:len(goodZip)-10]
	if err := ValidateZipReader(bytes.NewReader(trunc), int64(len(trunc))); err == nil {
		t.Fatal("ValidateZipReader(truncated) unexpectedly succeeded")
	}

	// Empty ZIP (0 entries) must fail.
	var emptyBuf bytes.Buffer
	ew := zip.NewWriter(&emptyBuf)
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ValidateZipReader(bytes.NewReader(emptyBuf.Bytes()), int64(emptyBuf.Len())); err == nil {
		t.Fatal("ValidateZipReader(empty) unexpectedly succeeded")
	}

	// Corrupt payload byte (CRC/deflate mismatch) must fail.
	zr, err := zip.NewReader(bytes.NewReader(goodZip), int64(len(goodZip)))
	if err != nil {
		t.Fatal(err)
	}
	dataOffset, err := zr.File[0].DataOffset()
	if err != nil {
		t.Fatal(err)
	}
	corrupt := append([]byte(nil), goodZip...)
	corrupt[dataOffset] ^= 0xff
	if err := ValidateZipReader(bytes.NewReader(corrupt), int64(len(corrupt))); err == nil {
		t.Fatal("ValidateZipReader(corrupt) unexpectedly succeeded")
	}
}

func TestURLBuilders(t *testing.T) {
	mURL, err := ManifestURL("https://oceans.navi-tech.net/api/", "2026-12-01", "2026-12-02")
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://oceans.navi-tech.net/api/sync/gnss/manifest?from=2026-12-01&to=2026-12-02"; mURL != want {
		t.Fatalf("ManifestURL = %q, want %q", mURL, want)
	}

	tailURL, err := ManifestURL("https://oceans.navi-tech.net/api/", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://oceans.navi-tech.net/api/sync/gnss/manifest"; tailURL != want {
		t.Fatalf("tail ManifestURL = %q, want %q", tailURL, want)
	}

	uURL, err := UploadURL("https://oceans.navi-tech.net/api", "2026-12-02", "NG01202612021400A.T04")
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://oceans.navi-tech.net/api/sync/gnss/file?date=2026-12-02&name=NG01202612021400A.T04"; uURL != want {
		t.Fatalf("UploadURL = %q, want %q", uURL, want)
	}
}
