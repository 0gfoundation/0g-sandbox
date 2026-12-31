package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	noRoomForCreate = "this provider has no room for another sandbox right now"
	noRoomForStart  = "this provider has no room to start the sandbox right now; its files are kept, try again later"
)

// The runtime refuses a create or a start on a full machine with a 400, in
// words about its own accounts and dashboard. For the caller it is a 503:
// nothing is wrong with the request, and it can succeed later.
func sayNoRoom(resp *http.Response) error {
	if resp.StatusCode != http.StatusBadRequest || resp.Request == nil {
		return nil
	}
	text := noRoomFor(resp.Request)
	if text == "" {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	if saysNoRoom(body) {
		resp.StatusCode, resp.Status = http.StatusServiceUnavailable, ""
		if body, err = json.Marshal(map[string]string{"error": text}); err != nil {
			return err
		}
		resp.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

func noRoomFor(req *http.Request) string {
	if req.Method != http.MethodPost {
		return ""
	}
	switch parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/"); {
	case len(parts) == 2 && parts[0] == "api" && parts[1] == "sandbox":
		return noRoomForCreate
	case len(parts) == 4 && parts[0] == "api" && parts[1] == "sandbox" && parts[3] == "start":
		return noRoomForStart
	}
	return ""
}

const diskIsFull = "Total disk limit exceeded"

var stoppingHelps = []string{"No available runners", "Total CPU limit exceeded", "Total memory limit exceeded"}

func saysNoRoom(body []byte) bool {
	return answerBeginsWith(body, diskIsFull) || answerBeginsWith(body, stoppingHelps...)
}

func answerBeginsWith(body []byte, starts ...string) bool {
	for _, text := range providerAnswerTexts(body) {
		for _, start := range starts {
			if strings.HasPrefix(text, start) {
				return true
			}
		}
	}
	return false
}
