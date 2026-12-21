// Package app 提供服务生命周期工具。
package app

import (
	"os"
	"os/signal"
	"syscall"
)

// WaitForSignal 阻塞直到收到 SIGINT/SIGTERM，用于优雅退出。
func WaitForSignal() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
}
