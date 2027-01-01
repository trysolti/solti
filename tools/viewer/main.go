// viewer — debug tool: attach to a session's live stdout relay (§7.3
// /view) and print every relayed frame to stdout.
//
// Usage:
//   go run ./tools/viewer -url ws://host:8080/view -token <jwt> -session <sid>
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/gorilla/websocket"
)

func main() {
	url := flag.String("url", "", "viewer WS URL (ws://host/view)")
	token := flag.String("token", "", "access JWT (§4)")
	session := flag.String("session", "", "agent-session id (room)")
	flag.Parse()
	if *url == "" || *session == "" {
		fmt.Fprintln(os.Stderr, "viewer: -url and -session are required")
		os.Exit(2)
	}
	dialURL := *url + "?session=" + *session
	if *token != "" {
		dialURL += "&token=" + *token
	}
	ws, _, err := websocket.DefaultDialer.Dial(dialURL, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "viewer dial:", err)
		os.Exit(1)
	}
	defer ws.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				fmt.Fprintln(os.Stderr, "viewer closed:", err)
				return
			}
			fmt.Println(string(msg))
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	select {
	case <-done:
	case <-sig:
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, "bye"), time.Now().Add(time.Second))
	}
}
