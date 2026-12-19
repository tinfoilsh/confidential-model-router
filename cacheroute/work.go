package cacheroute

import (
	"encoding/binary"
	"strconv"

	"github.com/cespare/xxhash/v2"
)

// Placement by prompt work needs two things of a request that its routing
// key does not tell: how many tokens its prompt has, and which earlier
// request it continues.

const (
	// promptBytesPerToken is how many bytes of prompt text are taken as one
	// token, a common ratio for English text and code.
	promptBytesPerToken = 4
	// promptTurnsCap bounds how many of a prompt's latest messages are each
	// taken as the possible end of the request that it continues.
	promptTurnsCap = 64
)

// mediaMembers are the members of a message part that hold media, whose
// bytes tell nothing of the prompt's tokens.
var mediaMembers = map[string]bool{
	"image_url":   true,
	"input_audio": true,
	"audio_url":   true,
	"video_url":   true,
	"file_data":   true,
}

// The bytes that open and close a list and an object in what hashPrompt
// writes.
var listOpen, listClose, objectOpen, objectClose = []byte{'['}, []byte{']'}, []byte{'{'}, []byte{'}'}

// promptWork reads a parsed body for placement by prompt work. tokens
// estimates the prompt's tokens from the bytes of its text. turns holds a
// hash of the prompt as it stood after each of its last promptTurnsCap
// messages, tools and instructions included and the whole prompt last, so
// that a prompt that extends another has the other's last turn among its
// own. answered reports that one of the messages is the model's.
func promptWork(body map[string]any, path string) (tokens int, turns []uint64, answered bool) {
	d := xxhash.New()
	text := hashPrompt(d, body["tools"])
	var messages any
	switch path {
	case "/v1/responses":
		text += hashPrompt(d, body["instructions"])
		messages = body["input"]
	case "/v1/completions":
		messages = body["prompt"]
	default:
		messages = body["messages"]
	}
	list, ok := messages.([]any)
	if !ok {
		list = []any{messages}
	}
	for i, message := range list {
		text += hashPrompt(d, message)
		if i >= len(list)-promptTurnsCap {
			turns = append(turns, d.Sum64())
		}
		if m, ok := message.(map[string]any); ok && (m["role"] == "assistant" || m["type"] == "function_call") {
			answered = true
		}
	}
	return text / promptBytesPerToken, turns, answered
}

// hashPrompt writes v to d as deterministic bytes: every leaf framed with
// its kind and length, object members in the order of their names, lists and
// objects opened and closed. It returns the bytes of prompt text in v, which
// are those of its strings and member names outside mediaMembers.
func hashPrompt(d *xxhash.Digest, v any) int {
	switch x := v.(type) {
	case nil:
		writeFramed(d, 'z', "")
		return 0
	case string:
		writeFramed(d, 's', x)
		return len(x)
	case bool:
		writeFramed(d, 'b', strconv.FormatBool(x))
		return 0
	case float64:
		writeFramed(d, 'n', strconv.FormatFloat(x, 'g', -1, 64))
		return 0
	case []any:
		text := 0
		d.Write(listOpen)
		for _, e := range x {
			text += hashPrompt(d, e)
		}
		d.Write(listClose)
		return text
	case map[string]any:
		text := 0
		d.Write(objectOpen)
		for _, k := range sortedKeys(x) {
			writeFramed(d, 'k', k)
			if n := hashPrompt(d, x[k]); !mediaMembers[k] {
				text += len(k) + n
			}
		}
		d.Write(objectClose)
		return text
	default:
		// json.Number renders via String(); anything else contributes
		// nothing.
		if s, ok := v.(interface{ String() string }); ok {
			writeFramed(d, 'n', s.String())
		}
		return 0
	}
}

// writeFramed writes kind, the length of s and s to d.
func writeFramed(d *xxhash.Digest, kind byte, s string) {
	var head [9]byte
	head[0] = kind
	binary.BigEndian.PutUint64(head[1:], uint64(len(s)))
	d.Write(head[:])
	d.WriteString(s)
}
