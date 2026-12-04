package helps

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"path"
	"strings"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	// TranscriptionSourceFormat is the entry protocol of POST /v1/audio/transcriptions.
	TranscriptionSourceFormat = "openai-transcription"
	// MaxTranscriptionFileBytes is OpenAI's documented per-file limit.
	MaxTranscriptionFileBytes = 25 << 20
	// MaxTranscriptionBodyBytes leaves room for the form fields and part headers.
	MaxTranscriptionBodyBytes = MaxTranscriptionFileBytes + 1<<20
	// maxTranscriptionFieldBytes bounds each text field; none of them is large.
	maxTranscriptionFieldBytes = 64 << 10
)

var (
	// ErrTranscriptionFileTooLarge marks a file over MaxTranscriptionFileBytes.
	ErrTranscriptionFileTooLarge = errors.New("file is larger than 25 MB")
)

// transcriptionTypes maps the accepted audio media types, and the extensions
// used when a client sends none, onto the five types the ChatGPT dictation
// route accepts.
var (
	transcriptionTypes = map[string]string{
		"audio/wav": "audio/wav", "audio/wave": "audio/wav", "audio/x-wav": "audio/wav",
		"audio/mpeg": "audio/mpeg", "audio/mp3": "audio/mpeg",
		"audio/mp4": "audio/mp4", "audio/m4a": "audio/mp4", "audio/x-m4a": "audio/mp4", "video/mp4": "audio/mp4",
		"audio/webm": "audio/webm", "video/webm": "audio/webm",
		"audio/ogg": "audio/ogg", "audio/opus": "audio/ogg",
	}
	transcriptionExtTypes = map[string]string{
		".wav": "audio/wav", ".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".mp4": "audio/mp4",
		".webm": "audio/webm", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg",
	}
	transcriptionTypeExts = map[string]string{
		"audio/wav": "wav", "audio/mpeg": "mp3", "audio/mp4": "m4a", "audio/webm": "webm", "audio/ogg": "ogg",
	}
)

// TranscriptionUpload describes a validated transcription form. It holds the
// file's metadata only; the audio stays in the original body.
type TranscriptionUpload struct {
	Model       string
	FileName    string
	ContentType string
	FileSize    int64
}

// LogSummary is what request logs record in place of the multipart body.
func (u TranscriptionUpload) LogSummary() string {
	return fmt.Sprintf("[audio omitted: %s, %d bytes]", u.ContentType, u.FileSize)
}

// TranscriptionResponseLogSummary is what request logs record in place of a transcript.
func TranscriptionResponseLogSummary(body []byte) []byte {
	return []byte(fmt.Sprintf("[transcript omitted: %d bytes]", len(body)))
}

// IsTranscriptionRequest reports whether opts carry a /v1/audio/transcriptions call.
func IsTranscriptionRequest(opts cliproxyexecutor.Options) bool {
	return strings.EqualFold(strings.TrimSpace(opts.SourceFormat.String()), TranscriptionSourceFormat)
}

// ParseTranscriptionUpload validates an OpenAI transcription form without
// copying the audio: it needs exactly one "file" part of an accepted audio
// type within MaxTranscriptionFileBytes, and a non-empty "model".
func ParseTranscriptionUpload(body []byte, contentType string) (TranscriptionUpload, error) {
	var upload TranscriptionUpload
	reader, errReader := transcriptionMultipartReader(body, contentType)
	if errReader != nil {
		return upload, errReader
	}
	files := 0
	for {
		part, errNext := reader.NextPart()
		if errNext == io.EOF {
			break
		}
		if errNext != nil {
			return upload, fmt.Errorf("invalid multipart body: %w", errNext)
		}
		switch {
		case part.FormName() == "file":
			files++
			mediaType, errType := transcriptionFileType(part.Header.Get("Content-Type"), part.FileName())
			if errType != nil {
				return upload, errType
			}
			size, errCopy := io.Copy(io.Discard, io.LimitReader(part, MaxTranscriptionFileBytes+1))
			if errCopy != nil {
				return upload, fmt.Errorf("invalid multipart body: %w", errCopy)
			}
			if size > MaxTranscriptionFileBytes {
				return upload, ErrTranscriptionFileTooLarge
			}
			upload.FileName, upload.ContentType, upload.FileSize = part.FileName(), mediaType, size
		case part.FormName() == "model":
			value, errRead := io.ReadAll(io.LimitReader(part, maxTranscriptionFieldBytes))
			if errRead != nil {
				return upload, fmt.Errorf("invalid multipart body: %w", errRead)
			}
			upload.Model = strings.TrimSpace(string(value))
		}
		if errClose := part.Close(); errClose != nil {
			return upload, fmt.Errorf("invalid multipart body: %w", errClose)
		}
	}
	switch {
	case files == 0:
		return upload, errors.New("file is required")
	case files > 1:
		return upload, errors.New("exactly one file is accepted")
	case upload.FileSize == 0:
		return upload, errors.New("file is empty")
	case upload.Model == "":
		return upload, errors.New("model is required")
	}
	return upload, nil
}

// BuildChatGPTTranscribeBody rewrites a transcription form into the single
// "file" part the ChatGPT dictation route takes. The other fields are dropped
// because that route accepts none of them. The audio is copied as bytes.
func BuildChatGPTTranscribeBody(body []byte, contentType string) ([]byte, string, error) {
	reader, errReader := transcriptionMultipartReader(body, contentType)
	if errReader != nil {
		return nil, "", errReader
	}
	var out bytes.Buffer
	out.Grow(len(body))
	writer := multipart.NewWriter(&out)
	for {
		part, errNext := reader.NextPart()
		if errNext == io.EOF {
			break
		}
		if errNext != nil {
			return nil, "", fmt.Errorf("invalid multipart body: %w", errNext)
		}
		if part.FormName() != "file" {
			continue
		}
		mediaType, errType := transcriptionFileType(part.Header.Get("Content-Type"), part.FileName())
		if errType != nil {
			return nil, "", errType
		}
		fileName := strings.TrimSpace(part.FileName())
		if fileName == "" {
			fileName = "audio." + transcriptionTypeExts[mediaType]
		}
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", multipart.FileContentDisposition("file", fileName))
		header.Set("Content-Type", mediaType)
		dst, errCreate := writer.CreatePart(header)
		if errCreate != nil {
			return nil, "", errCreate
		}
		if _, errCopy := io.Copy(dst, part); errCopy != nil {
			return nil, "", fmt.Errorf("invalid multipart body: %w", errCopy)
		}
		if errClose := writer.Close(); errClose != nil {
			return nil, "", errClose
		}
		return out.Bytes(), writer.FormDataContentType(), nil
	}
	return nil, "", errors.New("file is required")
}

func transcriptionMultipartReader(body []byte, contentType string) (*multipart.Reader, error) {
	mediaType, params, errParse := mime.ParseMediaType(contentType)
	if errParse != nil || !strings.EqualFold(mediaType, "multipart/form-data") {
		return nil, errors.New("Content-Type must be multipart/form-data")
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return nil, errors.New("multipart boundary is missing")
	}
	return multipart.NewReader(bytes.NewReader(body), boundary), nil
}

// transcriptionFileType returns the canonical audio type of a file part. A
// missing or generic part type falls back to the file name's extension.
func transcriptionFileType(partType, fileName string) (string, error) {
	mediaType := ""
	if partType = strings.TrimSpace(partType); partType != "" {
		parsed, _, errParse := mime.ParseMediaType(partType)
		if errParse == nil {
			mediaType = strings.ToLower(parsed)
		}
	}
	if mediaType == "" || mediaType == "application/octet-stream" {
		if canonical, ok := transcriptionExtTypes[strings.ToLower(path.Ext(fileName))]; ok {
			return canonical, nil
		}
	}
	if canonical, ok := transcriptionTypes[mediaType]; ok {
		return canonical, nil
	}
	return "", fmt.Errorf("file type %q is not supported; use wav, mp3, m4a, mp4, webm or ogg", partType)
}
