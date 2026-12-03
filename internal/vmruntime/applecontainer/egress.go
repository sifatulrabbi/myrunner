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

func startEgressRelay(socketPath, hostAddr string, logger *slog.Logger) (*egressRelay, error) {
	os.Remove(socketPath)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}
	go acceptAndForward(listener, hostAddr, logger)
	return &egressRelay{listener: listener}, nil
}

func (r *egressRelay) Close() error {
	return r.listener.Close()
}

func acceptAndForward(listener net.Listener, hostAddr string, logger *slog.Logger) {
	for {
		vmConn, err := listener.Accept()
		if err != nil {
			return
		}
		go forward(vmConn, hostAddr, logger)
	}
}

func forward(vmConn net.Conn, hostAddr string, logger *slog.Logger) {
	defer vmConn.Close()
	hostConn, err := net.Dial("tcp", hostAddr)
	if err != nil {
		logger.Warn("egress connection failed", "host_egress", hostAddr, "err", err)
		return
	}
	defer hostConn.Close()
	logger.Info("egress connection", "host_egress", hostAddr, "host_side_addr", hostConn.LocalAddr().String())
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
