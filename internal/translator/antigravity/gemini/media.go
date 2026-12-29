package gemini

import (
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

// ValidateAntigravityMediaMIMEType rejects absent, malformed or generic binary MIME types.
func ValidateAntigravityMediaMIMEType(value string) error {
	mediaType, _, errParse := mime.ParseMediaType(value)
	kind, subtype, ok := strings.Cut(mediaType, "/")
	if errParse != nil || !ok || kind == "*" || subtype == "*" {
		return &translatorcommon.UnsupportedPartError{Type: "attachment requires a valid MIME type"}
	}
	if mediaType == "application/octet-stream" || mediaType == "binary/octet-stream" {
		return &translatorcommon.UnsupportedPartError{Type: "attachment with an octet-stream MIME type"}
	}
	return nil
}

// ValidateAntigravityGeminiMedia checks actual Gemini media parts, including tool
// result attachments, without inspecting arbitrary tool arguments or result data.
func ValidateAntigravityGeminiMedia(request ojson.Result) error {
	var errMedia error
	request.Get("contents").ForEach(func(_, content ojson.Result) bool {
		errMedia = validateAntigravityMediaParts(content.Get("parts"))
		return errMedia == nil
	})
	if errMedia != nil {
		return errMedia
	}
	instruction := request.Get("systemInstruction")
	if !instruction.IsObject() {
		instruction = request.Get("system_instruction")
	}
	if !instruction.IsObject() {
		return nil
	}
	return validateAntigravityMediaParts(instruction.Get("parts"))
}

func validateAntigravityMediaParts(parts ojson.Result) error {
	var errMedia error
	visit := func(_, part ojson.Result) bool {
		for _, fields := range [][2]string{{"inlineData", "inline_data"}, {"fileData", "file_data"}} {
			media := part.Get(fields[0])
			if !media.IsObject() {
				media = part.Get(fields[1])
			}
			if media.IsObject() {
				if errValidate := ValidateAntigravityMediaMIMEType(antigravityMediaMIMEType(media)); errValidate != nil {
					errMedia = errValidate
					return false
				}
			}
		}
		for _, field := range []string{"functionResponse", "function_response"} {
			if errValidate := validateAntigravityMediaParts(part.Get(field + ".parts")); errValidate != nil {
				errMedia = errValidate
				return false
			}
		}
		return true
	}
	if parts.IsArray() {
		parts.ForEach(visit)
	} else if parts.IsObject() {
		visit(ojson.Result{}, parts)
	}
	return errMedia
}

func antigravityMediaMIMEType(media ojson.Result) string {
	if mimeType := media.Get("mimeType").String(); mimeType != "" {
		return mimeType
	}
	return media.Get("mime_type").String()
}

func isPlainAntigravityJSONString(value string) bool {
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b < 0x20 || b >= 0x80 || b == '"' || b == '\\' || b == '<' || b == '>' || b == '&' {
			return false
		}
	}
	return true
}

// isCanonicalAntigravityInlineDataPart reports whether part is already in the
// canonical `{"inlineData":{"mimeType":"...","data":"..."}}` shape with a valid
// MIME type and no snake_case aliases or extra fields that require rewriting.
func isCanonicalAntigravityInlineDataPart(part ojson.Result) (string, bool) {
	if !part.IsObject() {
		return "", false
	}
	var inline ojson.Result
	topKeys := 0
	topValid := true
	part.ForEach(func(key, val ojson.Result) bool {
		topKeys++
		if topKeys > 1 || key.Str != "inlineData" || !val.IsObject() {
			topValid = false
			return false
		}
		inline = val
		return true
	})
	if !topValid || topKeys != 1 {
		return "", false
	}
	var (
		mimeType  string
		mimeCount int
		dataCount int
		valid     = true
	)
	inline.ForEach(func(key, val ojson.Result) bool {
		switch key.Str {
		case "mimeType":
			mimeCount++
			if mimeCount > 1 || val.Type != ojson.String {
				valid = false
				return false
			}
			mimeType = val.Str
		case "data":
			dataCount++
			if dataCount > 1 || val.Type != ojson.String || val.Str == "" {
				valid = false
				return false
			}
		default:
			valid = false
			return false
		}
		return true
	})
	if !valid || mimeCount != 1 || dataCount != 1 {
		return "", false
	}
	if ValidateAntigravityMediaMIMEType(mimeType) != nil {
		return "", false
	}
	return mimeType, true
}

// AntigravityInlineDataPart constructs an attachment without re-parsing its body.
// MIME validation is separate so callers can distinguish invalid attachments
// from content their source protocol cannot represent as inline data.
func AntigravityInlineDataPart(mimeType, data string) []byte {
	if data == "" {
		return nil
	}
	if isPlainAntigravityJSONString(data) {
		if mimeJSON, errMarshal := json.Marshal(mimeType); errMarshal == nil {
			out := make([]byte, 0, len(`{"inlineData":{"mimeType":,"data":""}}`)+len(mimeJSON)+len(data))
			out = append(out, `{"inlineData":{"mimeType":`...)
			out = append(out, mimeJSON...)
			out = append(out, `,"data":"`...)
			out = append(out, data...)
			out = append(out, `"}}`...)
			return out
		}
	}
	partDoc := ojson.NewDocString(`{"inlineData":{"mimeType":"","data":""}}`)
	_ = partDoc.Set("inlineData.mimeType", mimeType)
	_ = partDoc.Set("inlineData.data", data)
	return partDoc.Bytes()
}

// NormalizeAntigravityOpenAIFileData resolves a file attachment from its data URL
// or filename. Unlabelled raw bytes still reach the MIME validator.
func NormalizeAntigravityOpenAIFileData(filename, fileData string) (mimeType, data string, ok bool) {
	if hasDataURLPrefix(fileData) {
		return NormalizeAntigravityOpenAIDataURL(fileData)
	}
	if mimeType, data, ok = translatorcommon.NormalizeOpenAIFileData(filename, "", fileData); ok {
		return mimeType, data, true
	}
	return "", fileData, fileData != ""
}

func hasDataURLPrefix(value string) bool {
	return len(value) >= 5 && strings.EqualFold(value[:5], "data:")
}

// NormalizeAntigravityOpenAIDataURL preserves a base64 data URL with an empty
// MIME type for validation. Remote URLs are not inline data.
func NormalizeAntigravityOpenAIDataURL(value string) (mimeType, data string, ok bool) {
	if !hasDataURLPrefix(value) {
		return "", "", false
	}
	if mimeType, data, ok = translatorcommon.NormalizeOpenAIFileData("", "", value); ok {
		return mimeType, data, true
	}
	metadata, payload, found := strings.Cut(value[5:], ",")
	mediaType, params, hasParams := strings.Cut(metadata, ";")
	if found && payload != "" && hasParams && strings.TrimSpace(mediaType) == "" {
		for field := range strings.SplitSeq(params, ";") {
			if strings.EqualFold(strings.TrimSpace(field), "base64") {
				return "", payload, true
			}
		}
	}
	return "", "", false
}

// AntigravityResponseMediaMIMEType returns the declared MIME type or sniffs a
// missing or generic type from a bounded prefix. Requests still reject generic MIME.
func AntigravityResponseMediaMIMEType(inline ojson.Result) string {
	if mimeType := antigravityMediaMIMEType(inline); strings.TrimSpace(mimeType) != "" {
		if ValidateAntigravityMediaMIMEType(mimeType) == nil {
			return mimeType
		}
		parsed, _, errParse := mime.ParseMediaType(mimeType)
		if errParse != nil || (parsed != "application/octet-stream" && parsed != "binary/octet-stream") {
			return ""
		}
	}
	var prefix [512]byte
	data := strings.TrimRight(inline.Get("data").String(), "\r\n")
	encoding := base64.RawStdEncoding
	if strings.HasSuffix(data, "=") {
		encoding = base64.StdEncoding
	}
	decoder := base64.NewDecoder(encoding, strings.NewReader(data))
	n, errRead := io.ReadFull(decoder, prefix[:])
	if errRead != nil && errRead != io.EOF && errRead != io.ErrUnexpectedEOF {
		return ""
	}
	mimeType := http.DetectContentType(prefix[:n])
	switch {
	case strings.HasPrefix(mimeType, "image/"), strings.HasPrefix(mimeType, "audio/"), strings.HasPrefix(mimeType, "video/"), mimeType == "application/pdf", mimeType == "application/ogg":
		return mimeType
	default:
		return ""
	}
}
