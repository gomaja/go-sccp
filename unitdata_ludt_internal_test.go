// Copyright 2019-2026 go-sccp authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package sccp

import (
	"bytes"
	"testing"
	"time"

	"github.com/gomaja/go-sccp/params"
)

// FuzzUnitdataLength checks both pointer widths and the optional part,
// including its final octet (Q.713 §§1.4-1.6, Tables 11-12 and 19-22).
func FuzzUnitdataLength(f *testing.F) {
	for mask := range uint8(8) {
		f.Add(mask, uint16(0))
		f.Add(mask, uint16(MaxLongData-1))
	}
	f.Fuzz(func(t *testing.T, mask uint8, size uint16) {
		gt, err := params.NewGlobalTitle4(0, params.NPISDNTelephony, params.NAIInternationalNumber, "4479001")
		if err != nil {
			t.Fatal(err)
		}
		a, b := params.NewGlobalTitleAddress(gt, 8), params.NewPointCodeAddress(1, 7)
		class := params.ProtocolClass{Class: 1}
		var seg *params.Segmentation
		var imp *params.Importance
		var raw []params.RawParameter
		if mask&1 != 0 {
			seg = &params.Segmentation{FirstSegment: true, RemainingSegments: 1, LocalReference: 0x123456}
		}
		if mask&2 != 0 {
			v := params.Importance(mask >> 5)
			imp = &v
		}
		if mask&4 != 0 {
			raw = []params.RawParameter{{Code: 0xf0, Value: bytes.Repeat([]byte{mask}, int(mask>>3))}}
		}
		// Leave room for both addresses within the one-octet optional pointer.
		short := bytes.Repeat([]byte{mask}, 1+int(size)%230)
		long := bytes.Repeat([]byte{mask}, 1+int(size)%MaxLongData)
		opts := MarshalOptions{MaxMessageSize: MaxBroadbandMessageSize}
		for _, m := range []Message{
			&UDT{ProtocolClass: class, CalledPartyAddress: a, CallingPartyAddress: b, Data: short},
			&UDTS{CalledPartyAddress: b, CallingPartyAddress: a, Data: short},
			&XUDT{ProtocolClass: class, HopCounter: 15, CalledPartyAddress: a, CallingPartyAddress: b, Data: short, Segmentation: seg, Importance: imp, Unrecognized: raw},
			&XUDTS{HopCounter: 15, CalledPartyAddress: b, CallingPartyAddress: a, Data: short, Segmentation: seg, Importance: imp, Unrecognized: raw},
			&LUDT{ProtocolClass: class, HopCounter: 15, CalledPartyAddress: a, CallingPartyAddress: b, Data: long, Segmentation: seg, Importance: imp, Unrecognized: raw},
			&LUDTS{HopCounter: 15, CalledPartyAddress: b, CallingPartyAddress: a, Data: long, Segmentation: seg, Importance: imp, Unrecognized: raw},
		} {
			n, optional := len(short), optionalLen(seg != nil, imp != nil, raw)
			switch m.(type) {
			case *UDT, *UDTS:
				optional = 0
			case *LUDT, *LUDTS:
				n = len(long)
			}
			want := unitdataLen(m.MessageType(), a.MarshalLen()+b.MarshalLen(), n, optional)
			wire, err := opts.Marshal(m)
			if err != nil || len(wire) != want {
				t.Fatalf("%s: encoded %d octets, want %d: %v", m.MessageType(), len(wire), want, err)
			}
			got, err := ParseMessage(wire)
			if err != nil {
				t.Fatal(err)
			}
			again, err := opts.Marshal(got)
			if err != nil || !bytes.Equal(again, wire) {
				t.Fatalf("%s: round trip changed message: %v", m.MessageType(), err)
			}
		}
	})
}

func TestUnitdataLUDTReferenceFreeze(t *testing.T) {
	now := time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)
	freeze := time.Minute
	s, err := NewStack(StackConfig{PointCode: 1, UseLUDT: true, MaxMessageSize: MaxBroadbandMessageSize,
		SegmentationReferenceFreeze: freeze, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	req := UnitdataRequest{CalledPartyAddress: params.NewPointCodeAddress(2, 8), CallingPartyAddress: params.NewPointCodeAddress(1, 7), Data: make([]byte, 1000)}
	res, err := s.Unitdata(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Transfers) != 1 {
		t.Fatalf("got %d transfers, want one LUDT", len(res.Transfers))
	}
	l, ok := res.Transfers[0].Message.(*LUDT)
	if !ok || l.Segmentation == nil {
		t.Fatal("want LUDT with segmentation parameter")
	}
	ref := l.Segmentation.LocalReference
	if got := s.frozenSegmentation[ref]; !got.Equal(now.Add(freeze)) {
		t.Fatalf("reference frozen until %v, want %v", got, now.Add(freeze))
	}
	// Force the allocator to revisit it just before and at expiry.
	now = now.Add(freeze - time.Nanosecond)
	s.nextSegmentationReference = ref
	req.MaxMessageSize = DefaultMaxMessageSize
	res, err = s.Unitdata(req)
	if err != nil {
		t.Fatal(err)
	}
	x, ok := res.Transfers[0].Message.(*XUDT)
	if !ok || x.Segmentation == nil || x.Segmentation.LocalReference == ref {
		t.Fatal("following segmented request reused frozen LUDT reference")
	}
	now = now.Add(time.Nanosecond)
	s.nextSegmentationReference = ref
	res, err = s.Unitdata(req)
	if err != nil {
		t.Fatal(err)
	}
	x = res.Transfers[0].Message.(*XUDT)
	if x.Segmentation.LocalReference != ref {
		t.Fatalf("expired LUDT reference not reusable: got %d, want %d", x.Segmentation.LocalReference, ref)
	}
}
