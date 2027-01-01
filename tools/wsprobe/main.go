// wsprobe — connect to the /tunnel endpoint as a worker and print every
// inbound frame (debug tool for the cron-dispatch path).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/gorilla/websocket"
)

func main() {
	url := flag.String("url", "", "tunnel WS URL")
	token := flag.String("token", "", "tunnel join token")
	dur := flag.Duration("dur", 75*time.Second, "listen window")
	flag.Parse()
	hdr := http.Header{"Authorization": []string{"Bearer " + *token}}
	dialer := &websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	ws, _, err := dialer.Dial(*url, hdr)
	if err != nil {
		fmt.Println("DIAL-ERR:", err)
		os.Exit(1)
	}
	ws.SetPingHandler(func(appData string) error {
		fmt.Println("PING-IN:", appData)
		return ws.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})
	ws.SetPongHandler(func(string) error { fmt.Println("PONG-IN"); return nil })
	fmt.Println("CONNECTED")
	deadline := time.After(*dur)
	for {
		select {
		case <-deadline:
			fmt.Println("WINDOW-DONE")
			return
		default:
		}
		ws.SetReadDeadline(time.Now().Add(*dur))
		_, msg, err := ws.ReadMessage()
		if err != nil {
			fmt.Println("READ-ERR:", err)
			return
		}
		// redact prompt values
		var m map[string]any
		if json.Unmarshal(msg, &m) == nil {
			if p, ok := m["prompt"].(string); ok && len(p) > 20 {
				m["prompt"] = p[:20] + "...[redacted]"
			}
			out, _ := json.Marshal(m)
			fmt.Println("FRAME:", string(out))
		} else {
			fmt.Println("FRAME-BIN:", len(msg), "bytes")
		}
	}
}
