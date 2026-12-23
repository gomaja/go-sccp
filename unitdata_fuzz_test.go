// Copyright 2019-2026 go-sccp authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package sccp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/gomaja/go-pointcode"
	"github.com/gomaja/go-sccp/params"
)

// FuzzUnitdataTransfer runs an N-UNITDATA request and scripts of received
// messages, segments among them, clock advances and subsystem changes against
// a stack with small reassembly bounds. After every step it checks the
// reassembly bookkeeping (ITU-T Q.714 (05/01) §4.1.1.2) and that every message
// the stack sends is a valid service message within its maximum message size.
// Requests vary the data, per-request maximum, UseXUDT and UseLUDT. Their encoded
// transfers must fit that maximum and deliver the original data to a second
// stack, with an LUDT carrying the whole request and relay segmentation data.
//
// A script is a sequence of steps: an operation octet, then for a message a
// two-octet length, least significant octet first, and the message octets.
func FuzzUnitdataTransfer(f *testing.F) {
	segment := func(ref uint32, first bool, rem uint8, n int, roe bool) []byte {
		x := &XUDT{ProtocolClass: params.ProtocolClass{Class: 1, ReturnOnError: roe}, HopCounter: 15, CalledPartyAddress: params.NewSSNAddress(8),
			CallingPartyAddress: params.NewSSNAddress(7), Data: make([]byte, n), Segmentation: &params.Segmentation{FirstSegment: first, RemainingSegments: rem, LocalReference: ref}}
		b, err := x.MarshalBinary()
		if err != nil {
			f.Fatal(err)
		}
		return b
	}
	step := func(op byte, msg []byte) []byte {
		return append([]byte{op, byte(len(msg)), byte(len(msg) >> 8)}, msg...)
	}
	script := func(steps ...[]byte) []byte {
		var b []byte
		for _, s := range steps {
			b = append(b, s...)
		}
		return b
	}
	seed := func(script []byte, size int) {
		for _, useLUDT := range []bool{false, true} {
			f.Add(script, size, useLUDT, false, bytes.Repeat([]byte{0xa5, 0x5a}, 300))
		}
	}
	seed(script(step(0, segment(1, true, 2, 200, true)), step(0, segment(1, false, 1, 200, false)), step(0, segment(1, false, 0, 100, false))), 0)
	seed(script(step(0, segment(2, true, 2, 200, true)), step(0, segment(2, false, 0, 200, true)), step(0, segment(2, false, 1, 200, true))), 0)
	seed(script(step(0, segment(3, false, 3, 100, true)), step(0, segment(3, false, 2, 100, true)), step(2, nil), step(0, segment(3, false, 1, 100, true))), 0)
	seed(script(step(0, segment(4, true, 3, 240, true)), step(3, nil), step(0, segment(4, false, 2, 240, true)), step(3, nil), step(0, segment(4, true, 1, 50, false))), 0)
	seed(script(step(0, segment(5, true, 15, 240, true)), step(0, segment(6, true, 15, 240, true)), step(0, segment(7, true, 15, 240, true)), step(0, segment(8, true, 1, 10, true))), 0)

	seed(script(step(0, segment(9, true, 1, 200, true)), step(128, segment(9, true, 1, 200, true)), step(0, segment(9, false, 0, 100, false)), step(128, segment(9, false, 0, 100, false))), 0)

	for _, size := range []int{0, minMessageSize, DefaultMaxMessageSize, MaxBroadbandMessageSize, -1, minMessageSize - 1, MaxBroadbandMessageSize + 1} {
		seed(script(), size)
	}

	for _, n := range []int{0, 1, 159, 160, 161, 255, 256, 1000, MaxLongData, MaxLongData + 1} {
		for _, useLUDT := range []bool{false, true} {
			f.Add([]byte{}, MaxBroadbandMessageSize, useLUDT, false, bytes.Repeat([]byte{0x37}, n))
		}
	}
	for _, limit := range []int{12, 13, 21, 22, 172, 267, 268, 282} {
		for _, n := range []int{limit - 12, limit - 11, 16 * (limit - 21), 16*(limit-21) + 1} {
			if n > 0 && n <= MaxLongData {
				f.Add([]byte{}, limit, false, false, bytes.Repeat([]byte{0x42}, n))
			}
		}
	}
	for _, limit := range []int{281, 282} {
		f.Add([]byte{}, limit, true, false, bytes.Repeat([]byte{0x42}, 256))
	}
	for _, limit := range []int{267, 268, 269, 281} {
		for _, n := range []int{254, 255} {
			f.Add([]byte{}, limit, true, true, bytes.Repeat([]byte{0x42}, n))
		}
	}

	f.Fuzz(func(t *testing.T, script []byte, size int, useLUDT, useXUDT bool, data []byte) {
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		s, err := NewStack(StackConfig{PointCode: 2, UseLUDT: useLUDT, UseXUDT: useXUDT, MaxReassemblies: 3, MaxReassemblyOctets: 600, MaxReassemblyOctetsPerPeer: 400,
			ReassemblyTimeout: 10 * time.Second, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		s.RegisterSubsystem(8)
		effectiveSize := size
		if effectiveSize == 0 {
			effectiveSize = s.cfg.MaxMessageSize
		}
		req := UnitdataRequest{CalledPartyAddress: params.NewSSNAddress(8), CallingPartyAddress: params.NewSSNAddress(7), ProtocolClass: uint8(len(data) & 1), Data: data, DPC: 2, MaxMessageSize: size}
		// Independent wire bounds for these two SSN-only addresses, with
		// no importance or Z. Q.713 (03/01) Tables 11, 19, 21 give 12
		// octets overhead for UDT, 14 for XUDT, 21 for segmented XUDT and 26 for LUDT
		// with relay segmentation. The XUDT optional pointer reaches
		// 255 - 8 = 247 data octets (§2.3). Q.714 (05/01) §4.1.1.1.2
		// permits at most 16 segments.
		var wantErr error
		var wantType MsgType
		singleXUDT := useXUDT && len(data) <= min(254, effectiveSize-14)
		switch {
		case len(data) == 0:
			wantErr = ErrInvalidRequest
		case len(data) > MaxLongData:
			wantErr = ErrSegmentation
		case size != 0 && (size < minMessageSize || size > MaxBroadbandMessageSize):
			wantErr = ErrInvalidRequest
		case singleXUDT:
			wantType = MsgTypeXUDT
		case !useXUDT && len(data) <= min(255, effectiveSize-12):
			wantType = MsgTypeUDT
		case useLUDT && len(data) <= effectiveSize-26:
			wantType = MsgTypeLUDT
		case len(data) <= 16*min(247, effectiveSize-21):
			wantType = MsgTypeXUDT
		default:
			wantErr = ErrSegmentation
		}
		outbound, requestErr := s.Unitdata(req)
		if !errors.Is(requestErr, wantErr) {
			t.Fatalf("N-UNITDATA %d octets, maximum %d: %v, want %v", len(data), size, requestErr, wantErr)
		}
		if requestErr != nil && len(outbound.Transfers) != 0 {
			t.Fatal("failed request sent data")
		}
		far, err := NewStack(StackConfig{PointCode: 2, MaxMessageSize: MaxBroadbandMessageSize})
		if err != nil {
			t.Fatal(err)
		}
		far.RegisterSubsystem(8)
		var delivered []*UnitdataIndication
		for _, out := range outbound.Transfers {
			if len(out.Data) > effectiveSize {
				t.Fatalf("N-UNITDATA maximum %d sent %d octets", effectiveSize, len(out.Data))
			}
			m, err := ParseMessage(out.Data)
			if err != nil {
				t.Fatalf("outbound message: %v", err)
			}
			if m.MessageType() != wantType {
				t.Fatalf("sent %s, want %s", m.MessageType(), wantType)
			}
			if x, ok := m.(*XUDT); ok && (x.Segmentation == nil) != singleXUDT {
				t.Fatalf("XUDT for %d octets, maximum %d: want unsegmented %t", len(data), effectiveSize, singleXUDT)
			}
			if l, ok := m.(*LUDT); ok {
				if !useLUDT || effectiveSize <= DefaultMaxMessageSize {
					t.Fatal("LUDT without opt-in and broadband maximum")
				}
				if len(outbound.Transfers) != 1 || !bytes.Equal(l.Data, data) {
					t.Fatal("LUDT did not carry the whole request alone")
				}
				if l.ProtocolClass.Class != req.ProtocolClass || l.Segmentation == nil || !l.Segmentation.FirstSegment || l.Segmentation.RemainingSegments != 0 || l.Segmentation.InSequenceDelivery != (req.ProtocolClass == 1) {
					t.Fatal("LUDT class or relay segmentation parameter differs")
				}
			}
			res := far.HandleTransfer(TransferIndication{RoutingLabel: out.RoutingLabel, Data: out.Data})
			if len(res.Discards) != 0 || len(res.Transfers) != 0 {
				t.Fatalf("round trip: %+v", res)
			}
			for _, ind := range res.Indications {
				u, ok := ind.(*UnitdataIndication)
				if !ok {
					t.Fatalf("round trip indication: %T", ind)
				}
				if u.Segments > 1 && (u.Segmentation == nil || !u.Segmentation.FirstSegment || int(u.Segmentation.RemainingSegments) != u.Segments-1) {
					t.Fatalf("reassembled indication has no first-segment identity: %+v", u)
				}
				delivered = append(delivered, u)
			}
		}
		if wantErr == nil {
			if len(delivered) != 1 || !bytes.Equal(delivered[0].Data, data) || delivered[0].ProtocolClass != req.ProtocolClass || delivered[0].Segments != len(outbound.Transfers) {
				t.Fatalf("round trip delivered %d indications for %d octets", len(delivered), len(data))
			}
		}
		available := true
		check := func(res Result) {
			t.Helper()
			for _, out := range res.Transfers {
				m, err := ParseMessage(out.Data)
				if err != nil || len(out.Data) > s.cfg.MaxMessageSize {
					t.Fatalf("sent %d octets that do not decode: %v", len(out.Data), err)
				}
				switch m.MessageType() {
				case MsgTypeUDTS, MsgTypeXUDTS, MsgTypeLUDTS, MsgTypeCREF, MsgTypeERR, MsgTypeRLC:
				default:
					t.Fatalf("an end node sent %s", m.MessageType())
				}
			}
			for _, ind := range res.Indications {
				if u, ok := ind.(*UnitdataIndication); ok && (len(u.Data) == 0 || len(u.Data) > MaxLongData) {
					t.Fatalf("delivered %d octets", len(u.Data))
				}
			}
			for _, ind := range res.Indications {
				if u, ok := ind.(*UnitdataIndication); ok && u.Segments > 1 &&
					(u.Segmentation == nil || !u.Segmentation.FirstSegment || int(u.Segmentation.RemainingSegments) != u.Segments-1) {
					t.Fatalf("reassembled indication has no first-segment identity: %+v", u)
				}
			}
			for _, d := range res.Discards {
				if errors.Is(d.Reason, ErrReassembly) && (d.Segmentation == nil ||
					!strings.Contains(d.Reason.Error(), fmt.Sprintf("reference %#06x", d.Segmentation.LocalReference))) {
					t.Fatalf("reassembly discard has no reference: %+v", d)
				}
				if !errors.Is(d.Reason, ErrSyntax) && !errors.Is(d.Reason, ErrUndeliverable) && !errors.Is(d.Reason, ErrReassembly) &&
					!errors.Is(d.Reason, ErrIncompleteAddress) && !errors.Is(d.Reason, ErrNotSupported) &&
					!errors.Is(d.Reason, ErrConnectionNotFound) && !errors.Is(d.Reason, ErrConnectionReference) && !errors.Is(d.Reason, ErrConnectionState) {
					t.Fatalf("unclassified discard: %v", d.Reason)
				}
			}
			slots, orphans, octets := 0, 0, 0
			peers := make(map[reassemblyPeer]int)
			for key, p := range s.reassemblies {
				switch {
				case p.key != key:
					t.Fatal("a process is filed under another key")
				case p.timer == nil || p.timer.index < 0:
					t.Fatal("a process or record has no running timer")
				case p.failed && (p.parts != nil || p.first.data != nil || p.octets != 0):
					t.Fatal("a record of a failed message holds data")
				case p.orphan && !p.failed:
					t.Fatal("a process marked as having none")
				case p.orphan:
					orphans++
				default:
					// A process, or the record that took its place.
					slots++
					held := 0
					for _, part := range p.parts {
						if len(part) == 0 || cap(part) != len(part) {
							t.Fatalf("segment length %d, capacity %d", len(part), cap(part))
						}
						held += len(part)
					}
					octets += held
					peers[reassemblyPeer{ni: key.label.NI, opc: key.label.OPC}] += held
					if held != p.octets || held > p.segments*len(p.first.data) || held > MaxLongData {
						t.Fatalf("process holds %d octets, accounted %d, first %d", held, p.octets, len(p.first.data))
					}
				}
			}
			if slots != s.reassemblySlots || slots > s.cfg.MaxReassemblies || orphans != s.orphanRecords || orphans > s.cfg.MaxReassemblies ||
				octets != s.reassemblyOctets || octets > s.cfg.MaxReassemblyOctets {
				t.Fatalf("%d slots hold %d octets (accounted %d slots, %d octets), %d records of messages with no process (accounted %d)",
					slots, octets, s.reassemblySlots, s.reassemblyOctets, orphans, s.orphanRecords)
			}
			for peer, held := range peers {
				if held == 0 {
					delete(peers, peer)
				} else if held > s.cfg.MaxReassemblyOctetsPerPeer {
					t.Fatalf("peer %v holds %d octets, more than %d", peer, held, s.cfg.MaxReassemblyOctetsPerPeer)
				}
			}
			if !maps.Equal(peers, s.peerOctets) {
				t.Fatalf("octets by peer %v, accounted %v", peers, s.peerOctets)
			}
		}
		for len(script) > 0 {
			op := script[0]
			script = script[1:]
			switch op % 4 {
			case 0, 1:
				if len(script) < 2 {
					return
				}
				n := min(int(binary.LittleEndian.Uint16(script)), len(script)-2)
				msg := script[2 : 2+n]
				script = script[2+n:]
				// Bit 4 moves the message to another link, another SLS; bit 5
				// to another peer, another OPC; bits 6-7 select the network.
				check(s.HandleTransfer(TransferIndication{RoutingLabel: RoutingLabel{OPC: 1 + uint32(op>>5&1), DPC: 2, SLS: op >> 4 & 1, NI: pointcode.NetworkIndicator(op >> 6)}, Data: msg}))
			case 2:
				now = now.Add(time.Duration(op>>2) * time.Second)
				check(s.HandleTimeout())
			case 3:
				available = !available
				s.SetSubsystemAvailable(8, available)
			}
		}
		now = now.Add(time.Hour)
		check(s.HandleTimeout())
		// A process that T(reassembly) ends leaves the record of its message
		// for one more period.
		now = now.Add(time.Hour)
		check(s.HandleTimeout())
		if len(s.reassemblies) != 0 || s.reassemblyOctets != 0 || len(s.peerOctets) != 0 || s.reassemblySlots != 0 || s.orphanRecords != 0 {
			t.Fatalf("after every timer: %d entries, %d octets, %d slots, %d records", len(s.reassemblies), s.reassemblyOctets, s.reassemblySlots, s.orphanRecords)
		}
	})
}
