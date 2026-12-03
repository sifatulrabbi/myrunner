package egressproxy

import (
	"bytes"
	"encoding/json"
	"io"
)

type decisionLog struct {
	logs    io.Writer
	refused func(source, destination, reason string)
	partial []byte
}

func (d *decisionLog) Write(p []byte) (int, error) {
	d.partial = append(d.partial, p...)
	for {
		end := bytes.IndexByte(d.partial, '\n')
		if end < 0 {
			return len(p), nil
		}
		d.line(d.partial[:end+1])
		d.partial = d.partial[end+1:]
	}
}

func (d *decisionLog) flush() {
	if len(d.partial) > 0 {
		d.line(append(d.partial, '\n'))
		d.partial = nil
	}
}

func (d *decisionLog) line(line []byte) {
	d.logs.Write(line)
	var decision struct {
		Msg         string `json:"msg"`
		Allow       *bool  `json:"allow"`
		Source      string `json:"inbound_remote_addr"`
		Destination string `json:"requested_host"`
		Reason      string `json:"decision_reason"`
	}
	if d.refused == nil || json.Unmarshal(line, &decision) != nil {
		return
	}
	if decision.Msg == "CANONICAL-PROXY-DECISION" && decision.Allow != nil && !*decision.Allow {
		d.refused(decision.Source, decision.Destination, decision.Reason)
	}
}
