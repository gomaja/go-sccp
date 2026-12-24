// Copyright 2019-2026 go-sccp authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package sccp_test

import (
	"bytes"
	"testing"

	"github.com/gomaja/go-sccp"
	"github.com/gomaja/go-sccp/params"
)

// FuzzCanonicalMessage varies the output buffer layout for every hand-coded
// Q.713 Table 1 vector. The vector supplies an independent length and encoding.
func FuzzCanonicalMessage(f *testing.F) {
	for i := range vectors {
		f.Add(uint8(i), uint8(1), uint16(64))
	}
	f.Fuzz(func(t *testing.T, index, prefix uint8, extra uint16) {
		v := vectors[int(index)%len(vectors)]
		want := unhex(t, v.wire)
		m, err := sccp.ParseMessage(want)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, int(prefix), int(prefix)+int(extra%512))
		for i := range buf {
			buf[i] = byte(i)
		}
		before := bytes.Clone(buf)
		opts := sccp.MarshalOptions{MaxMessageSize: len(want)}
		appended, err := opts.Append(buf, m)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := opts.Marshal(m)
		if err != nil || !bytes.Equal(wire, want) || !bytes.Equal(appended[:prefix], before) || !bytes.Equal(appended[prefix:], want) {
			t.Fatalf("%s: marshal %x, append %x, want %x after %x: %v", v.name, wire, appended, want, before, err)
		}
	})
}

// FuzzManagementRoundTrip checks the six Q.713 Tables 24 and 25 formats
// inside each of the connectionless envelopes allowed by §5.1.
func FuzzManagementRoundTrip(f *testing.F) {
	for i := range uint8(6) {
		f.Add(i, uint16(0x3fff), uint8(7))
	}
	f.Fuzz(func(t *testing.T, kind uint8, pc uint16, level uint8) {
		m := sccp.SCMG{Type: sccp.SCMGTypeSSA + sccp.SCMGType(kind%6), AffectedSSN: 6, AffectedPointCode: pc & params.MaxPointCode}
		n := 5
		if m.Type == sccp.SCMGTypeSSC {
			m.AffectedSSN = sccp.SCMGSubsystemNumber
			m.CongestionLevel = 1 + level%8
			m.AffectedService = sccp.SCCPService(level % 3)
			n++
		}
		data, err := m.MarshalBinary()
		if err != nil || len(data) != n {
			t.Fatalf("SCMG length %d, want %d: %v", len(data), n, err)
		}
		a := params.NewSSNAddress(sccp.SCMGSubsystemNumber)
		for _, msg := range []sccp.Message{
			&sccp.UDT{CalledPartyAddress: a, CallingPartyAddress: a, Data: data},
			&sccp.XUDT{CalledPartyAddress: a, CallingPartyAddress: a, HopCounter: 15, Data: data},
			&sccp.LUDT{CalledPartyAddress: a, CallingPartyAddress: a, HopCounter: 15, Data: data},
		} {
			wire, err := msg.MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			s := newStack(t, newClock(), pcB, sccp.StackConfig{}, sccp.SCMGSubsystemNumber)
			u := onlyUnitdata(t, s.HandleTransfer(sccp.TransferIndication{Data: wire}))
			var got sccp.SCMG
			if err := got.UnmarshalBinary(u.Data); err != nil || got != m {
				t.Fatalf("%s: got %v, want %v: %v", msg.MessageType(), got, m, err)
			}
		}
	})
}

// FuzzOrderedReassembly checks Q.714 §§4.1.1.1.2 and 4.1.1.2.2 with
// two interleaved, individually ordered requests. Both send and receive
// buffers are reused immediately after handoff.
func FuzzOrderedReassembly(f *testing.F) {
	f.Add(uint16(0), uint16(0), uint32(0x55))
	f.Add(uint16(3696), uint16(3695), uint32(0xaaaaaaaa))
	f.Fuzz(func(t *testing.T, a, b uint16, order uint32) {
		clock := newClock()
		sender := newStack(t, clock, pcA, sccp.StackConfig{})
		receiver := newStack(t, clock, pcB, sccp.StackConfig{MaxReassemblies: 2, MaxReassemblyOctets: 2 * sccp.MaxLongData}, 8)
		var streams [2][]sccp.TransferRequest
		var want [2][]byte
		for i, size := range []uint16{a, b} {
			want[i] = payload(256 + int(size)%(sccp.MaxLongData-255))
			want[i][0] = byte(i)
			req := request(bytes.Clone(want[i]))
			req.ProtocolClass = uint8(i)
			streams[i] = mustUnitdata(t, sender, req)
			clear(req.Data)
		}
		for len(streams[0])+len(streams[1]) != 0 {
			i := int(order & 1)
			order >>= 1
			if len(streams[i]) == 0 {
				i = 1 - i
			}
			tr := streams[i][0]
			streams[i] = streams[i][1:]
			x := tr.Message.(*sccp.XUDT)
			if int(x.Segmentation.RemainingSegments) != len(streams[i]) || x.Segmentation.FirstSegment != x.ProtocolClass.ReturnOnError {
				t.Fatalf("incorrect segment header: %v", x.Segmentation)
			}
			r := receiver.HandleTransfer(sccp.TransferIndication{RoutingLabel: tr.RoutingLabel, Data: tr.Data})
			clear(tr.Data)
			if len(streams[i]) > 0 {
				if len(r.Indications)+len(r.Discards)+len(r.Transfers) != 0 {
					t.Fatalf("premature result: %+v", r)
				}
				continue
			}
			u := onlyUnitdata(t, r)
			if int(u.ProtocolClass) != i || !bytes.Equal(u.Data, want[i]) {
				t.Fatalf("wrong delivery for stream %d", i)
			}
		}
		if _, ok := receiver.NextTimeout(); ok {
			t.Fatal("timer still running after both deliveries")
		}
	})
}
