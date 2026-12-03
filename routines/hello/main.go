// hello — демо-рутина: печатает JSON с именем машины и текстом args.message.
// JSON приходит первым аргументом или со stdin. Битый JSON не валит рутину:
// это проверка связи, ответ всё равно должен уйти.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"time"
)

type Args struct {
	Message string `json:"message"`
}

type Result struct {
	Status    string `json:"status"`
	Host      string `json:"host"`
	GOOS      string `json:"goos"`
	GOARCH    string `json:"goarch"`
	NumCPU    int    `json:"num_cpu"`
	Timestamp string `json:"timestamp"`
	Message   string `json:"message,omitempty"`
}

func main() {
	var args Args
	if len(os.Args) > 1 {
		_ = json.Unmarshal([]byte(os.Args[1]), &args)
	}
	if args.Message == "" {
		_ = json.NewDecoder(os.Stdin).Decode(&args)
	}
	host, _ := os.Hostname()
	res := Result{
		Status:    "ok",
		Host:      host,
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		NumCPU:    runtime.NumCPU(),
		Timestamp: time.Now().Format(time.RFC3339),
		Message:   args.Message,
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
}
