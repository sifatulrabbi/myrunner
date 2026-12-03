package applecontainer

import (
	"io"
	"log/slog"
	"net"
	"os"
)

type egressRelay struct {
	listener net.Listener
}

func startEgressRelay(socketPath string, dial func() (net.Conn, error), logger *slog.Logger) (*egressRelay, error) {
	os.Remove(socketPath)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}
	go acceptAndForward(listener, dial, logger)
	return &egressRelay{listener: listener}, nil
}

func (r *egressRelay) Close() error {
	return r.listener.Close()
}

func acceptAndForward(listener net.Listener, dial func() (net.Conn, error), logger *slog.Logger) {
	for {
		vmConn, err := listener.Accept()
		if err != nil {
			return
		}
		go forward(vmConn, dial, logger)
	}
}

func forward(vmConn net.Conn, dial func() (net.Conn, error), logger *slog.Logger) {
	defer vmConn.Close()
	hostConn, err := dial()
	if err != nil {
		logger.Warn("egress connection failed", "err", err)
		return
	}
	defer hostConn.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(hostConn, vmConn); closeWrite(hostConn); done <- struct{}{} }()
	go func() { io.Copy(vmConn, hostConn); closeWrite(vmConn); done <- struct{}{} }()
	<-done
	<-done
}

func closeWrite(conn net.Conn) {
	if halfCloser, ok := conn.(interface{ CloseWrite() error }); ok {
		halfCloser.CloseWrite()
	}
}
