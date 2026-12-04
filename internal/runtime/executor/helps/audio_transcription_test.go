package helps

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/textproto"
	"testing"
)

func transcriptionForm(t *testing.T, filename, partType string, data []byte) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if errWrite := writer.WriteField("model", "m"); errWrite != nil {
		t.Fatal(errWrite)
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", multipart.FileContentDisposition("file", filename))
	if partType != "" {
		header.Set("Content-Type", partType)
	}
	part, errCreate := writer.CreatePart(header)
	if errCreate != nil {
		t.Fatal(errCreate)
	}
	if _, errWrite := part.Write(data); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errClose := writer.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	return body.Bytes(), writer.FormDataContentType()
}

func TestParseTranscriptionUploadNormalizesTypes(t *testing.T) {
	for _, tc := range []struct {
		filename, partType, want string
	}{
		{"a.wav", "audio/x-wav", "audio/wav"},
		{"a.mp3", "audio/mpeg", "audio/mpeg"},
		{"a.m4a", "audio/x-m4a", "audio/mp4"},
		{"a.webm", "audio/webm;codecs=opus", "audio/webm"},
		{"a.ogg", "", "audio/ogg"},
		{"a.mp3", "application/octet-stream", "audio/mpeg"},
	} {
		body, contentType := transcriptionForm(t, tc.filename, tc.partType, []byte{0, 1, 2})
		upload, errParse := ParseTranscriptionUpload(body, contentType)
		if errParse != nil || upload.ContentType != tc.want || upload.FileSize != 3 || upload.Model != "m" {
			t.Fatalf("%s %q: upload = %+v, err = %v; want type %s", tc.filename, tc.partType, upload, errParse, tc.want)
		}
	}
	body, contentType := transcriptionForm(t, "a.flac", "audio/flac", []byte{0})
	if _, errParse := ParseTranscriptionUpload(body, contentType); errParse == nil {
		t.Fatal("audio/flac was accepted")
	}
	body, contentType = transcriptionForm(t, "a.wav", "audio/wav", make([]byte, MaxTranscriptionFileBytes+1))
	if _, errParse := ParseTranscriptionUpload(body, contentType); !errors.Is(errParse, ErrTranscriptionFileTooLarge) {
		t.Fatalf("oversized file error = %v", errParse)
	}
}

func TestBuildChatGPTTranscribeBodyNamesAFileWithoutOne(t *testing.T) {
	body, contentType := transcriptionForm(t, "", "audio/mpeg", []byte("ID3"))
	out, outType, errBuild := BuildChatGPTTranscribeBody(body, contentType)
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	upload, errParse := ParseTranscriptionUpload(append([]byte(nil), out...), outType)
	// The rebuilt body has no model field, so only the file metadata is checked.
	if errParse == nil || upload.FileName != "audio.mp3" || upload.ContentType != "audio/mpeg" {
		t.Fatalf("rebuilt file = %+v, err = %v", upload, errParse)
	}
}
