package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

func stopResponse(reason, id string) *http.Response {
	payload, _ := json.Marshal(map[string]string{"code": "conflict", "message": fmt.Sprintf("run %s is closed (%s)", id, reason)})
	return &http.Response{StatusCode: 409, Body: io.NopCloser(bytes.NewReader(payload))}
}
