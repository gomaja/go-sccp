// Copyright 2019-2026 go-sccp authors. All rights reserved.
// Use of this source code is governed by a MIT-style license that can be
// found in the LICENSE file.

package sccp

import (
	"bytes"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"
	"time"

	"github.com/gomaja/go-pointcode"
	"github.com/gomaja/go-sccp/params"
)

// MaxSegments is the largest number of segments of one message, ITU-T Q.714
// (05/01) §4.1.1.1.2: "A maximum of 16 segments can be sent for one
// N-UNITDATA request primitive."
const MaxSegments = params.MaxRemainingSegments + 1

// UnitdataRequest is an N-UNITDATA request, ITU-T Q.711 (03/01) Table 12.
type UnitdataRequest struct {
	CalledPartyAddress params.PartyAddress
	// CallingPartyAddress must be routable with a nonzero SSN for ReturnOnError
	// and identify the sender for segmentation, including a relay's LUDT.
	CallingPartyAddress params.PartyAddress

	// ProtocolClass is 0, or 1 to have the messages with the same
	// SequenceControl delivered in sequence: they share one signalling link
	// selection (ITU-T Q.714 (05/01) §4.1).
	ProtocolClass   uint8
	SequenceControl uint8

	// ReturnOnError asks for the message return procedure (§4.2).
	ReturnOnError bool
	Importance    *params.Importance

	// Data is the user data, 1 to 3952 octets (§4.1.1.1.1).
	Data []byte

	// MaxMessageSize is the largest SCCP message the request may produce, in
	// octets: the maximum of the MTP-SAP its messages leave on, smaller or
	// larger than the stack's, since the segment size follows "local knowledge
	// of the network status" (ITU-T Q.714 (05/01) §4.1.1.1.2). Zero selects
	// StackConfig.MaxMessageSize; otherwise it is 11 to MaxBroadbandMessageSize.
	// With StackConfig.UseLUDT, it also bounds the single LUDT.
	// One Stack thus serves routes of different sizes with one set of
	// segmentation local references; two Stacks of one signalling point would
	// allocate theirs independently and could give one calling party the same
	// reference while either message is reassembled (§§4.1.1.1.2, 4.1.1.2.2).
	MaxMessageSize int

	// DPC is the 14-bit point code of the SCCP node the message goes to.
	// Zero selects the point code of CalledPartyAddress.
	DPC uint32
}

// Unitdata runs an N-UNITDATA request.
//
// User data that fits one message within the request's maximum message size
// goes in a UDT, or an XUDT when the request has an importance or the stack is
// configured with UseXUDT. With UseLUDT, user data that no UDT or XUDT carries
// goes in one LUDT when that fits, with the segmentation parameter for a relay
// that segments it (ITU-T Q.714 (05/01) §4.1.1.1.2, last item; ITU-T Q.713
// (03/01) Table 21 Note 1). Otherwise longer user data is segmented into at
// most 16 XUDT messages (§4.1.1.1.2), as is user data longer than the
// segmentation threshold Z that one UDT or XUDT carries (§4.1.1.1.1). Every
// segment is protocol class 1 with the same called and calling party
// addresses, DPC and SLS, and carries
// the segmentation parameter with the first-segment bit on the first, the
// in-sequence delivery option of the request, the remaining segment count and
// one segmentation local reference. Segments are as equal in size as
// possible, the first being the largest, so that the total is at most the
// first segment's length times the number of segments. Return on error is
// requested in the first segment only (§4.1.1.1.3), so that a failure anywhere
// comes back as the first segment, which carries the SCCP user's own
// identification (ITU-T Q.715 (04/02) §8.3.1.6).
//
// The error is ErrInvalidRequest or ErrSegmentation; the Result then holds
// only what the timers that were due produced.
func (s *Stack) Unitdata(req UnitdataRequest) (Result, error) {
	now := s.lockEvent()
	defer s.mu.Unlock()
	var res Result
	s.expire(now, &res)
	transfers, err := s.unitdata(now, req)
	if err != nil {
		return res, err
	}
	if len(res.Transfers) == 0 {
		res.Transfers = transfers
	} else {
		res.Transfers = append(res.Transfers, transfers...)
	}
	return res, nil
}

func (s *Stack) unitdata(now time.Time, req UnitdataRequest) ([]TransferRequest, error) {
	switch {
	case req.ProtocolClass > 1:
		return nil, fmt.Errorf("%w: protocol class %d is not connectionless", ErrInvalidRequest, req.ProtocolClass)
	case len(req.Data) == 0:
		return nil, fmt.Errorf("%w: no user data", ErrInvalidRequest)
	case len(req.Data) > MaxLongData:
		// §4.1.1.1.1: "If the length of the user data is greater than 3952
		// octets then the error treatment shall apply."
		return nil, fmt.Errorf("%w: %d octets of user data exceed %d", ErrSegmentation, len(req.Data), MaxLongData)
	}
	messageSize := req.MaxMessageSize
	if messageSize == 0 {
		messageSize = s.cfg.MaxMessageSize
	}
	if messageSize < minMessageSize || messageSize > MaxBroadbandMessageSize {
		return nil, fmt.Errorf("%w: maximum message size %d, want %d to %d", ErrInvalidRequest, messageSize, minMessageSize, MaxBroadbandMessageSize)
	}
	if err := checkCalledAddress(s.cfg.NetworkIndicator, req.CalledPartyAddress); err != nil {
		return nil, err
	}
	if err := checkNetworkAddress(s.cfg.NetworkIndicator, &req.CallingPartyAddress, "calling"); err != nil {
		return nil, err
	}
	// Q.713 §5.1 and Q.714 §5.1. Management traffic is exchanged
	// between SCMG subsystems, using class 0 with no return option.
	calledSCMG := req.CalledPartyAddress.HasSSN && req.CalledPartyAddress.SSN == SCMGSubsystemNumber
	callingSCMG := req.CallingPartyAddress.HasSSN && req.CallingPartyAddress.SSN == SCMGSubsystemNumber
	if (calledSCMG || callingSCMG) && (calledSCMG != callingSCMG || !req.CalledPartyAddress.RouteOnSSN ||
		!req.CallingPartyAddress.RouteOnSSN || req.ProtocolClass != 0 || req.ReturnOnError) {
		return nil, fmt.Errorf("%w: SCMG requires SSN routing on SSN 1 at both ends, class 0 and no return option", ErrInvalidRequest)
	}
	// Q.713 (03/01) §3.5 and Q.714 (05/01) §4.2 swap the addresses on
	// return. LocalGlobalTitle can recognize a GT but cannot supply an SSN.
	if req.ReturnOnError && (!req.CallingPartyAddress.HasSSN || req.CallingPartyAddress.SSN == 0) {
		return nil, fmt.Errorf("%w: return on error requires a nonzero calling party SSN", ErrInvalidRequest)
	}
	if !hasAddressElement(req.CallingPartyAddress) && !req.CallingPartyAddress.IndicatorOnly() {
		// Q.713 (03/01) Table 11 Note 2 and Table 19 Note 3: an address carries an
		// element, or is the address indicator alone with bits 1-7 zero.
		return nil, fmt.Errorf("%w: calling party address without an address element", ErrInvalidRequest)
	}
	// Validate the address encodings once and save their lengths for sizing.
	var buf [params.MaxVariableLength]byte
	called, err := req.CalledPartyAddress.AppendBinary(buf[:0])
	if err != nil {
		return nil, fmt.Errorf("%w: called party address: %w", ErrInvalidRequest, err)
	}
	calling, err := req.CallingPartyAddress.AppendBinary(buf[:0])
	if err != nil {
		return nil, fmt.Errorf("%w: calling party address: %w", ErrInvalidRequest, err)
	}
	if err := checkImportance(req.Importance); err != nil {
		return nil, err
	}
	dpc := req.DPC
	if dpc == 0 {
		if !req.CalledPartyAddress.HasPointCode {
			return nil, fmt.Errorf("%w: no DPC and no point code in the called party address", ErrInvalidRequest)
		}
		dpc = uint32(req.CalledPartyAddress.PointCode)
	}
	// ITU-T Q.704 (07/96) §§2.2.1-2.2.2: the DPC has 14 bits.
	if dpc > params.MaxPointCode {
		return nil, fmt.Errorf("%w: destination point code %d exceeds %d", ErrInvalidRequest, dpc, params.MaxPointCode)
	}
	limits := MarshalOptions{MaxMessageSize: messageSize}
	// Q.714 §4.1.1.1.1. A local threshold can rule out a single
	// message before any copying. With UseLUDT we still need to distinguish
	// a threshold decision from a UDT or XUDT that cannot fit.
	z := s.cfg.SegmentationThreshold
	withinThreshold := z == 0 || len(req.Data) <= z
	var single Message
	var wire []byte
	if withinThreshold || s.cfg.UseLUDT {
		single, wire = s.singleMessage(req, limits)
	}
	unsegmented := single != nil && withinThreshold
	// Q.713 (03/01) §3.5, Q.714 (05/01) §§2.7.1, 4.2. A return swaps
	// the addresses. Every segment needs an unambiguous caller, including
	// segments that a relay may make from an LUDT (§4.1.1.1.2).
	if req.ReturnOnError || !unsegmented {
		if err := checkAddressRoute(req.CallingPartyAddress, "calling"); err != nil {
			return nil, err
		}
	}
	label := RoutingLabel{OPC: s.cfg.PointCode, DPC: dpc, SLS: s.sls(req.ProtocolClass, req.SequenceControl), NI: s.cfg.NetworkIndicator}
	if unsegmented {
		return []TransferRequest{{RoutingLabel: label, Message: single, Data: wire}}, nil
	}
	// All address contents and fixed fields are already validated. Check
	// Table 21 before cloning the data or freezing a relay reference.
	addresses := len(called) + len(calling)
	if s.cfg.UseLUDT && single == nil && len(called) <= params.MaxVariableLength && len(calling) <= params.MaxVariableLength &&
		unitdataLen(MsgTypeLUDT, addresses, len(req.Data), optionalLen(true, req.Importance != nil, nil)) <= messageSize {
		ref, err := s.allocateSegmentationReference(now)
		if err != nil {
			return nil, err
		}
		l := &LUDT{
			ProtocolClass:       params.ProtocolClass{Class: req.ProtocolClass, ReturnOnError: req.ReturnOnError},
			HopCounter:          s.cfg.HopCounter,
			CalledPartyAddress:  req.CalledPartyAddress.Clone(),
			CallingPartyAddress: req.CallingPartyAddress.Clone(),
			Data:                clone(req.Data),
			Importance:          limitImportance(MsgTypeLUDT, req.Importance),
			// A relay may segment it: Q.713 (03/01) Table 21 Note 1;
			// Q.714 (05/01) §4.1.1.1.2, last item. Keep the requested
			// class, which the relay copies into the in-sequence option.
			Segmentation: &params.Segmentation{FirstSegment: true, InSequenceDelivery: req.ProtocolClass == 1, LocalReference: ref},
		}
		b, err := limits.Marshal(l)
		if err != nil {
			return nil, fmt.Errorf("%w: LUDT: %w", ErrSegmentation, err)
		}
		return []TransferRequest{{RoutingLabel: label, Message: l, Data: b}}, nil
	}

	capacity := segmentCapacity(addresses, req.Importance != nil, messageSize)
	if z != 0 {
		capacity = min(capacity, z)
	}
	if capacity < 1 {
		return nil, fmt.Errorf("%w: the addresses leave no room for user data in a segment", ErrSegmentation)
	}
	n := (len(req.Data) + capacity - 1) / capacity
	if n > MaxSegments {
		return nil, fmt.Errorf("%w: %d octets need %d segments of at most %d octets, more than %d", ErrSegmentation, len(req.Data), n, capacity, MaxSegments)
	}
	ref, err := s.allocateSegmentationReference(now)
	if err != nil {
		return nil, err
	}

	transfers := make([]TransferRequest, 0, n)
	// Q.714 §4.1.1.1.2. Put the longer segments first, copying each
	// payload once into its own exact-length buffer.
	q, r := len(req.Data)/n, len(req.Data)%n
	off := 0
	for i := range n {
		size := q
		if i < r {
			size++
		}
		chunk := clone(req.Data[off : off+size])
		off += size
		x := &XUDT{
			ProtocolClass:       params.ProtocolClass{Class: 1, ReturnOnError: req.ReturnOnError && i == 0},
			HopCounter:          s.cfg.HopCounter,
			CalledPartyAddress:  req.CalledPartyAddress.Clone(),
			CallingPartyAddress: req.CallingPartyAddress.Clone(),
			Data:                chunk,
			Segmentation: &params.Segmentation{
				FirstSegment:       i == 0,
				InSequenceDelivery: req.ProtocolClass == 1,
				RemainingSegments:  uint8(n - 1 - i),
				LocalReference:     ref,
			},
			Importance: limitImportance(MsgTypeXUDT, req.Importance),
		}
		b, err := limits.Marshal(x)
		if err != nil {
			return nil, fmt.Errorf("%w: segment %d: %w", ErrSegmentation, i, err)
		}
		transfers = append(transfers, TransferRequest{RoutingLabel: label, Message: x, Data: b})
	}
	return transfers, nil
}

// singleMessage returns the unsegmented UDT or XUDT and its encoding,
// or nil for both if the data does not fit.
func (s *Stack) singleMessage(req UnitdataRequest, limits MarshalOptions) (Message, []byte) {
	extended := s.cfg.UseXUDT || req.Importance != nil
	// Q.713 (03/01) Table 19 Note 1 caps XUDT at 254 even when the
	// one-octet length indicator and the MTP-SAP could carry 255.
	if len(req.Data) > maxData || (extended && len(req.Data) > maxXUDTData) {
		return nil, nil
	}
	class := params.ProtocolClass{Class: req.ProtocolClass, ReturnOnError: req.ReturnOnError}
	data := clone(req.Data)
	var m Message
	if extended {
		m = &XUDT{ProtocolClass: class, HopCounter: s.cfg.HopCounter, CalledPartyAddress: req.CalledPartyAddress.Clone(),
			CallingPartyAddress: req.CallingPartyAddress.Clone(), Data: data, Importance: limitImportance(MsgTypeXUDT, req.Importance)}
	} else {
		m = &UDT{ProtocolClass: class, CalledPartyAddress: req.CalledPartyAddress.Clone(), CallingPartyAddress: req.CallingPartyAddress.Clone(), Data: data}
	}
	wire, err := limits.Marshal(m)
	if err != nil {
		return nil, nil
	}
	return m, wire
}

// segmentCapacity returns the most user data one segment of the request can
// carry: Y of ITU-T Q.713 (03/01) Table 19 Note 1 for these addresses, at most
// 247 octets with three-octet addresses and the segmentation parameter. It is
// bounded by the data length indicator, the maximum message size and the
// one-octet pointer to the optional part.
func segmentCapacity(addressOctets int, importance bool, messageSize int) int {
	// Q.713 (03/01) §4.18, Table 19. Three fixed octets, four pointers,
	// three length indicators, the addresses and the optional part.
	const fixed = 3 + 4
	variable := 3 + addressOctets
	optional := optionalLen(true, importance, nil)
	// §2.3. The final pointer starts at its own octet and spans all
	// mandatory variable parameters. If it fits, so do the other pointers.
	const maxPointer = 1<<8 - 1
	return max(0, min(maxSegmentData, maxPointer-1-variable, messageSize-fixed-variable-optional))
}

func cloneImportance(i *params.Importance) *params.Importance {
	if i == nil {
		return nil
	}
	return new(*i)
}

// Q.704 (07/96) §14.2.2 reserves NI 01 for international use.
func international(ni pointcode.NetworkIndicator) bool {
	return ni == pointcode.NIInternational || ni == pointcode.NIInternationalSpare
}

func checkCalledAddress(ni pointcode.NetworkIndicator, a params.PartyAddress) error {
	if err := checkNetworkAddress(ni, &a, "called"); err != nil {
		return err
	}
	return checkAddressRoute(a, "called")
}

// Q.713 (03/01) §§3.4.1, 3.4.2.3.4, Annex B.2 items 1-2 and Q.714
// (05/01) §2.7.2. On the international network an unknown SSN is
// encoded as zero. Any GT carried across the boundary uses GTI 4.
func checkNetworkAddress(ni pointcode.NetworkIndicator, a *params.PartyAddress, role string) error {
	if a == nil {
		return nil
	}
	// Q.713 §3.4.2.2 reserves 255 for SSN expansion in both networks.
	if a.HasSSN && a.SSN == 255 {
		return fmt.Errorf("%w: reserved %s party SSN 255", ErrInvalidRequest, role)
	}
	if !international(ni) {
		return nil
	}
	switch {
	case a.NationalUse:
		return fmt.Errorf("%w: national-use bit in international %s party address", ErrInvalidRequest, role)
	case !a.HasSSN:
		return fmt.Errorf("%w: international %s party address without SSN", ErrInvalidRequest, role)
	case !a.RouteOnSSN && a.GlobalTitle == nil:
		return fmt.Errorf("%w: international %s party address routed on GT without GT", ErrInvalidRequest, role)
	case a.GlobalTitle != nil && a.GlobalTitle.Indicator != params.GTITTNPESNAI:
		return fmt.Errorf("%w: international %s party global title requires GTI 4", ErrInvalidRequest, role)
	}
	return nil
}

// checkAddressRoute refuses a called party address the originating node must
// not send, ITU-T Q.714 (05/01) §2.2.2.1: routed on SSN, it carries a subsystem
// number other than 0 (item 2; §3.8.3.3 b6); with SSN 0 or none it carries a
// global title and is routed on GT (item 3: "the routing indicator shall be
// set to "Route on GT""), SSN 0 without a global title being incomplete (item
// 5); routed on GT, it carries a global title (§3.8.3.3 b7).
func checkAddressRoute(a params.PartyAddress, role string) error {
	switch {
	case a.RouteOnSSN && (!a.HasSSN || a.SSN == 0):
		return fmt.Errorf("%w: %s party address routed on SSN without a subsystem number", ErrInvalidRequest, role)
	case !a.RouteOnSSN && a.GlobalTitle == nil:
		return fmt.Errorf("%w: %s party address routed on GT without GT", ErrInvalidRequest, role)
	}
	return nil
}

// checkImportance refuses an importance the parameter cannot carry, ITU-T
// Q.713 (03/01) §3.19.
func checkImportance(i *params.Importance) error {
	if i == nil {
		return nil
	}
	var b [1]byte
	if _, err := i.AppendBinary(b[:0]); err != nil {
		return fmt.Errorf("%w: importance: %w", ErrInvalidRequest, err)
	}
	return nil
}

// limitImportance returns the importance of a message produced by an SCCP
// user's primitive: the requested one, at most the maximum of ITU-T Q.714
// (05/01) Table 2 for the message type (§2.6.2 a)). Without a request the
// parameter stays absent and the default of Table 2 applies. The result is a
// copy.
func limitImportance(t MsgType, i *params.Importance) *params.Importance {
	if i == nil {
		return nil
	}
	limit := params.Importance(6) // DT1, RLSD, UDT, XUDT, LUDT
	switch t {
	case MsgTypeCR, MsgTypeCC, MsgTypeCREF:
		limit = 4
	}
	return new(min(*i, limit))
}

type frozenReference struct {
	ref   uint32
	until time.Time
}

// allocateSegmentationReference returns a 24-bit segmentation local reference
// that is not frozen, and freezes it (ITU-T Q.714 (05/01) §4.1.1.1.2; the
// mechanism is implementation dependent, footnote 7).
func (s *Stack) allocateSegmentationReference(now time.Time) (uint32, error) {
	queue := s.frozenSegmentationOrder
	head := s.frozenSegmentationHead
	for head < len(queue) && !queue[head].until.After(now) {
		f := queue[head]
		if until, ok := s.frozenSegmentation[f.ref]; ok && until.Equal(f.until) {
			delete(s.frozenSegmentation, f.ref)
		}
		queue[head] = frozenReference{}
		head++
	}
	// Reuse small queues between bursts, but release large backing arrays
	// once drained. A frozenReference occupies 32 bytes on 64-bit systems.
	const maxIdleReferences = 256
	if head > 0 && head == len(queue) {
		if cap(queue) > maxIdleReferences {
			queue = nil
		}
		s.frozenSegmentationOrder = queue[:0]
		head = 0
	} else if head > 0 && head >= len(queue)-head {
		// Each expiry pays for moving at most one live reference.
		n := copy(queue, queue[head:])
		clear(queue[n:])
		s.frozenSegmentationOrder = queue[:n]
		head = 0
	}
	s.frozenSegmentationHead = head

	if len(s.frozenSegmentation) > params.MaxSegmentationLocalReference {
		return 0, fmt.Errorf("%w: every segmentation local reference is frozen", ErrSegmentation)
	}
	for {
		ref := s.nextSegmentationReference & params.MaxSegmentationLocalReference
		s.nextSegmentationReference = (ref + 1) & params.MaxSegmentationLocalReference
		if _, frozen := s.frozenSegmentation[ref]; frozen {
			continue
		}
		until := now.Add(s.cfg.SegmentationReferenceFreeze)
		s.frozenSegmentation[ref] = until
		s.frozenSegmentationOrder = append(s.frozenSegmentationOrder, frozenReference{ref, until})
		return ref, nil
	}
}

// unitdata holds the fields the connectionless procedures use from a UDT,
// XUDT or LUDT.
type unitdata struct {
	label        RoutingLabel
	typ          MsgType
	class        params.ProtocolClass
	hop          params.HopCounter
	hasHop       bool
	called       params.PartyAddress
	calling      params.PartyAddress
	data         []byte
	segmentation *params.Segmentation
	importance   *params.Importance
}

func unitdataOf(label RoutingLabel, m Message) unitdata {
	switch m := m.(type) {
	case *UDT:
		return unitdata{label: label, typ: MsgTypeUDT, class: m.ProtocolClass, called: m.CalledPartyAddress, calling: m.CallingPartyAddress, data: m.Data}
	case *XUDT:
		return unitdata{label: label, typ: MsgTypeXUDT, class: m.ProtocolClass, hop: m.HopCounter, hasHop: true, called: m.CalledPartyAddress,
			calling: m.CallingPartyAddress, data: m.Data, segmentation: m.Segmentation, importance: m.Importance}
	case *LUDT:
		return unitdata{label: label, typ: MsgTypeLUDT, class: m.ProtocolClass, hop: m.HopCounter, hasHop: true, called: m.CalledPartyAddress,
			calling: m.CallingPartyAddress, data: m.Data, segmentation: m.Segmentation, importance: m.Importance}
	}
	panic(fmt.Sprintf("sccp: unitdataOf(%T)", m))
}

// routing outcomes
type routeVerdict int

const (
	routeDeliver routeVerdict = iota
	routeReturn
	routeDiscard
)

// route applies ITU-T Q.714 (05/01) §2.3.1 to a message the MTP delivered to
// this node. local is the final translation of a global title at this node
// (StackConfig.LocalGlobalTitle). The reason accompanies routeDiscard.
func route(called params.PartyAddress, hop params.HopCounter, hasHop, local bool) (uint8, params.ReturnCause, routeVerdict, error) {
	if called.RouteOnSSN {
		switch {
		case !called.HasSSN:
			// §3.8.3.3 b6: "no SSN is included although the routing
			// indicator indicates 'Route on SSN'", a syntax error.
			return 0, 0, routeDiscard, fmt.Errorf("%w: called party address routed on SSN without SSN", ErrSyntax)
		case called.SSN != 0:
			return called.SSN, 0, routeDeliver, nil
		case called.GlobalTitle == nil:
			// §2.2.2.1 item 4: SSN 0 and no GT, incomplete address.
			return 0, 0, routeDiscard, ErrIncompleteAddress
		}
		// §2.2.2.1 item 2: a global title and SSN 0 go to translation.
	} else if called.GlobalTitle == nil {
		// §3.8.3.3 b7: "no GT is included although the routing indicator
		// indicates 'Route on GT'", a syntax error.
		return 0, 0, routeDiscard, fmt.Errorf("%w: called party address routed on GT without GT", ErrSyntax)
	}
	// §2.3.1 item 3: the hop counter is decremented and a value of zero is a
	// hop counter violation (§2.8.6).
	if hasHop && hop <= 1 {
		return 0, params.ReturnCauseHopCounterViolation, routeReturn, nil
	}
	if !local || !called.HasSSN || called.SSN == 0 {
		// §2.8.2: no translation for this address, or a translation to route
		// on SSN while no SSN is present.
		return 0, params.ReturnCauseNoTranslationForThisSpecificAddress, routeReturn, nil
	}
	return called.SSN, 0, routeDeliver, nil
}

// subsystemCause reports whether a local subsystem can receive a message, and
// the return cause when it cannot.
func (s *Stack) subsystemCause(ssn uint8) (params.ReturnCause, bool) {
	available, registered := s.subsystems[ssn]
	switch {
	case !registered:
		return params.ReturnCauseUnequippedUser, false // §2.8.5
	case !available:
		return params.ReturnCauseSubsystemFailure, false // §2.8.3 item 3)
	}
	return 0, true
}

func (s *Stack) handleUnitdata(now time.Time, label RoutingLabel, m Message, local bool, res *Result) {
	u := unitdataOf(label, m)
	switch {
	case u.class.Class > 1:
		res.discardUnitdata(&u, fmt.Errorf("%w: protocol class %d in a connectionless message", ErrSyntax, u.class.Class))
		return
	case segmented(u.segmentation) && u.class.Class != 1:
		// Q.714 §§4.1.1.1.2, 4.1.1.2.2 and 4.3. The user's class is
		// in the C bit. Every segment travels as class 1.
		res.discardUnitdata(&u, fmt.Errorf("%w: segment with protocol class %d", ErrSyntax, u.class.Class))
		return
	case len(u.data) == 0:
		// The data parameter carries at least one octet (ITU-T Q.713 (03/01)
		// Tables 11, 19 and 21); an empty one is a construction error (Q.714
		// (05/01) §3.8.3.3 b1), discarded (§4.3), with no user data to deliver.
		res.discardUnitdata(&u, fmt.Errorf("%w: no user data", ErrSyntax))
		return
	}
	ssn, cause, verdict, reason := route(u.called, u.hop, u.hasHop, local)
	switch verdict {
	case routeDiscard:
		res.discardUnitdata(&u, reason)
		return
	case routeReturn:
		s.reject(&u, u.class.ReturnOnError, cause, undeliverable(cause), res)
		alertHopCounter(label, u.typ, cause, res)
		return
	}

	if segmented(u.segmentation) {
		s.reassemble(now, &u, ssn, res)
		return
	}
	if cause, ok := s.subsystemCause(ssn); !ok {
		s.reject(&u, u.class.ReturnOnError, cause, undeliverable(cause), res)
		return
	}
	res.Indications = append(res.Indications, &UnitdataIndication{
		RoutingLabel:        label,
		MessageType:         u.typ,
		CalledPartyAddress:  u.called,
		CallingPartyAddress: u.calling,
		Segmentation:        copySegmentation(u.segmentation),
		ProtocolClass:       u.class.Class,
		ReturnOnError:       u.class.ReturnOnError,
		Importance:          u.importance,
		Data:                u.data,
		Segments:            1,
	})
}

// alertHopCounter alerts maintenance to a hop counter violation, ITU-T Q.714
// (05/01) §2.3.1 item 3: "In addition, maintenance functions are alerted".
func alertHopCounter(label RoutingLabel, t MsgType, cause params.ReturnCause, res *Result) {
	if cause == params.ReturnCauseHopCounterViolation {
		res.Indications = append(res.Indications, &MaintenanceIndication{RoutingLabel: label, MessageType: t, Reason: ErrHopCounterViolation})
	}
}

func undeliverable(cause params.ReturnCause) error {
	return fmt.Errorf("%w: %s", ErrUndeliverable, cause)
}

func copySegmentation(seg *params.Segmentation) *params.Segmentation {
	if seg == nil {
		return nil
	}
	return new(*seg)
}

func (r *Result) discardUnitdata(u *unitdata, reason error) {
	r.Discards = append(r.Discards, Discard{RoutingLabel: u.label, MessageType: u.typ,
		CallingPartyAddress: u.calling.Clone(), Segmentation: copySegmentation(u.segmentation), Reason: reason})
}

// reject records an undeliverable message as discarded and runs the message
// return procedure for it when return on error was requested.
func (s *Stack) reject(u *unitdata, returnOnError bool, cause params.ReturnCause, reason error, res *Result) {
	res.discardUnitdata(u, reason)
	if returnOnError {
		s.returnMessage(u, cause, res)
	}
}

// returnMessage runs the message return procedure, ITU-T Q.714 (05/01) §4.2,
// for an undeliverable UDT, XUDT or LUDT that requested it: a UDTS, XUDTS or
// LUDTS goes back to the originating point with the addresses swapped, a
// fresh hop counter and the user data, truncated when the service message
// would exceed the maximum message size (§4.2, last paragraph; §4.1.2). A
// returned segment keeps its segmentation parameter (§4.1.1.2.3: "The
// reassembly function will never change the segment number of the segments
// to be returned").
func (s *Stack) returnMessage(u *unitdata, cause params.ReturnCause, res *Result) {
	var seg *params.Segmentation
	if u.segmentation != nil {
		seg = new(*u.segmentation)
	}
	xudts := func(data []byte) Message {
		return &XUDTS{ReturnCause: cause, HopCounter: s.cfg.HopCounter, CalledPartyAddress: u.calling, CallingPartyAddress: u.called, Data: data, Segmentation: seg}
	}
	var build func([]byte) Message
	switch u.typ {
	case MsgTypeUDT:
		build = func(data []byte) Message {
			return &UDTS{ReturnCause: cause, CalledPartyAddress: u.calling, CallingPartyAddress: u.called, Data: data}
		}
	case MsgTypeXUDT:
		build = xudts
	case MsgTypeLUDT:
		build = func(data []byte) Message {
			return &LUDTS{ReturnCause: cause, HopCounter: s.cfg.HopCounter, CalledPartyAddress: u.calling, CallingPartyAddress: u.called, Data: data, Segmentation: seg}
		}
	}
	// An LUDT comes back as an LUDTS (§4.2: "an LUDTS message should be used
	// in response to an LUDT message"), truncated to a short LUDTS when it
	// does not fit (ITU-T Q.715 (04/02) §8.3.1.6). Only when no LUDTS can be
	// built does it come back as an XUDTS, truncated the same way (§4.2: "the
	// user data will be truncated to fit into one XUDTS message").
	m, b, err := s.fitReturn(build, u.data)
	if err != nil && u.typ == MsgTypeLUDT {
		m, b, err = s.fitReturn(xudts, u.data)
	}
	if err != nil {
		res.discardUnitdata(u, fmt.Errorf("%w: %s, and the service message cannot be built: %w", ErrUndeliverable, cause, err))
		return
	}
	res.Transfers = append(res.Transfers, TransferRequest{RoutingLabel: originLabel(u.label, u.calling), Message: m, Data: b})
}

// fitReturn builds a service message with as much of data as fits the maximum
// message size.
func (s *Stack) fitReturn(build func([]byte) Message, data []byte) (Message, []byte, error) {
	limits := MarshalOptions{MaxMessageSize: s.cfg.MaxMessageSize}
	if len(data) == 0 {
		// An empty data parameter cannot be encoded; nothing to return.
		return nil, nil, fmt.Errorf("%w: no user data to return", ErrInvalidMessage)
	}
	m := build(clone(data))
	b, err := limits.Marshal(m)
	if err == nil {
		return m, b, nil
	}
	if !errors.Is(err, ErrMessageTooLong) && !errors.Is(err, ErrInvalidMessage) {
		return nil, nil, err
	}
	// The longest prefix that encodes: fitting is monotonic in the length.
	lo, hi := 0, min(len(data), MaxLongData)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if _, err := limits.Marshal(build(data[:mid])); err == nil {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo == 0 {
		return nil, nil, err
	}
	m = build(clone(data[:lo]))
	b, err = limits.Marshal(m)
	return m, b, err
}

// handleService delivers a received UDTS, XUDTS or LUDTS to the local user as
// an N-NOTICE indication (ITU-T Q.714 (05/01) §4.2). A service message is
// never returned: when it cannot be delivered it is discarded. Returned
// segments are not reassembled, which §4.2 leaves to the implementation.
func (s *Stack) handleService(label RoutingLabel, m Message, local bool, res *Result) {
	n := &NoticeIndication{RoutingLabel: label, MessageType: m.MessageType()}
	var hop params.HopCounter
	switch m := m.(type) {
	case *UDTS:
		n.ReasonForReturn, n.CalledPartyAddress, n.CallingPartyAddress, n.Data = m.ReturnCause, m.CalledPartyAddress, m.CallingPartyAddress, m.Data
	case *XUDTS:
		n.ReasonForReturn, n.CalledPartyAddress, n.CallingPartyAddress, n.Data = m.ReturnCause, m.CalledPartyAddress, m.CallingPartyAddress, m.Data
		n.Importance, n.Segmentation, hop = m.Importance, m.Segmentation, m.HopCounter
	case *LUDTS:
		n.ReasonForReturn, n.CalledPartyAddress, n.CallingPartyAddress, n.Data = m.ReturnCause, m.CalledPartyAddress, m.CallingPartyAddress, m.Data
		n.Importance, n.Segmentation, hop = m.Importance, m.Segmentation, m.HopCounter
	}
	// Q.713 Tables 12, 20 and 22, Q.714 §§3.8.3.3 b1 and 4.3.
	if len(n.Data) == 0 {
		res.discard(label, n.MessageType, fmt.Errorf("%w: no returned user data", ErrSyntax))
		return
	}
	ssn, cause, verdict, reason := route(n.CalledPartyAddress, hop, n.MessageType != MsgTypeUDTS, local)
	switch verdict {
	case routeDiscard:
		res.discard(label, n.MessageType, reason)
		return
	case routeReturn:
		res.discard(label, n.MessageType, undeliverable(cause))
		alertHopCounter(label, n.MessageType, cause, res)
		return
	}
	// §2.3.1 item 2 b): a message for an unavailable subsystem goes to the
	// return procedure, which discards a service message (§4.2 b)).
	if cause, ok := s.subsystemCause(ssn); !ok {
		res.discard(label, n.MessageType, undeliverable(cause))
		return
	}
	res.Indications = append(res.Indications, n)
}

// reassemblyPeer identifies a signalling point in its network,
// ITU-T Q.711 (03/01) §6.1.1.2.2.
type reassemblyPeer struct {
	ni  pointcode.NetworkIndicator
	opc uint32
}

func (l RoutingLabel) peer() reassemblyPeer {
	return reassemblyPeer{ni: l.NI, opc: l.OPC}
}

// reassemblyKey identifies a reassembly process by "the unique combination of
// the Calling Party Address, MTP routing information, and the Segmentation
// Local Reference" (ITU-T Q.714 (05/01) §4.1.1.2.2). The MTP routing
// information is the whole RoutingLabel, its network included: §4.1.1.1.2
// sends every segment with "identical MTP routing information (DPC, SLS)".
type reassemblyKey struct {
	label     RoutingLabel
	calling   string
	reference uint32
}

type reassembly struct {
	key   reassemblyKey
	first unitdata // first.data shares the first entry in parts

	segments      int // number announced by the first segment
	parts         [][]byte
	octets        int // sum of the lengths of parts
	returnOnError bool
	timer         *timer

	// failed marks the record of a message whose reassembly failed: its
	// other segments are discarded, since "only one XUDTS/LUDTS message will
	// be sent" for a reassembly error (§4.2). The record holds no data and
	// lasts T(reassembly). orphan marks the record of a message that had no
	// process: its first segment was refused or never arrived. firstKnown
	// and firstHash identify the first segment of the failed message, so
	// that a duplicate of it is told from the first segment of a new message
	// with the same reference.
	failed, orphan, firstKnown bool
	firstHash                  uint64
}

// segmentHash identifies a segment by its user data and remaining segment
// count, with a seed of the stack's own.
func (s *Stack) segmentHash(u *unitdata) uint64 {
	var h maphash.Hash
	h.SetSeed(s.segmentSeed)
	_, _ = h.Write(u.data)
	_ = h.WriteByte(u.segmentation.RemainingSegments)
	return h.Sum64()
}

// sameAddress compares decoded elements, ignoring storage identity and
// spare bits (Q.714 §1.1.4.4). The GT address information is variable length.
func sameAddress(a, b params.PartyAddress) bool {
	ga, gb := a.GlobalTitle, b.GlobalTitle
	a.GlobalTitle, b.GlobalTitle = nil, nil
	if a != b {
		return false
	}
	if ga == nil || gb == nil {
		return ga == gb
	}
	return ga.Indicator == gb.Indicator && ga.TranslationType == gb.TranslationType &&
		ga.NumberingPlan == gb.NumberingPlan && ga.EncodingScheme == gb.EncodingScheme &&
		ga.NatureOfAddress == gb.NatureOfAddress && ga.OddDigits == gb.OddDigits &&
		bytes.Equal(ga.AddressInformation, gb.AddressInformation)
}

// reassemble runs ITU-T Q.714 (05/01) §4.1.1.2 for a segment. The subsystem
// is checked for every segment (§2.3.1 item 2 b)): a segment for an
// unavailable subsystem cannot be delivered, and neither can the message it
// belongs to.
func (s *Stack) reassemble(now time.Time, u *unitdata, ssn uint8, res *Result) {
	var address [params.MaxVariableLength]byte
	calling, err := u.calling.AppendBinary(address[:0])
	if err != nil {
		res.discardUnitdata(u, fmt.Errorf("%w: calling party address for reference %#06x: %w", ErrReassembly, u.segmentation.LocalReference, err))
		return
	}
	seg := u.segmentation
	key := reassemblyKey{label: u.label, calling: string(calling), reference: seg.LocalReference}
	p := s.reassemblies[key]

	if p != nil && p.failed {
		if !seg.FirstSegment || !p.firstKnown || p.firstHash == s.segmentHash(u) {
			// The rest of a failed message, duplicates included, and its
			// first segment when that was never seen: discarded without
			// another return.
			res.discardUnitdata(u, fmt.Errorf("%w: segment of a failed message, reference %#06x", ErrReassembly, key.reference))
			return
		}
		// Another first segment starts a new message with the reference.
		s.endReassembly(p)
		p = nil
	}

	if seg.FirstSegment && p != nil {
		// §4.1.1.2.1: a first segment for a busy reference discards the
		// segments received so far and returns the new message.
		s.endReassembly(p)
		res.discardUnitdata(&p.first, fmt.Errorf("%w: a new first segment arrived for reference %#06x", ErrReassembly, key.reference))
		cause, reason := params.ReturnCauseErrorInMessageTransport, fmt.Errorf("%w: first segment for reference %#06x, which is busy", ErrReassembly, key.reference)
		if c, ok := s.subsystemCause(ssn); !ok {
			cause, reason = c, undeliverable(c)
		}
		s.rejectSegment(now, key, u, cause, reason, res)
		return
	}
	if cause, ok := s.subsystemCause(ssn); !ok {
		if p == nil {
			s.rejectSegment(now, key, u, cause, undeliverable(cause), res)
			return
		}
		// The process returns its first segment, once, when any of its
		// segments asked for it (§4.1.1.2.3).
		p.returnOnError = p.returnOnError || u.class.ReturnOnError
		s.failReassembly(now, p, cause, undeliverable(cause), res)
		res.discardUnitdata(u, undeliverable(cause))
		return
	}

	if seg.FirstSegment {
		if s.reassemblySlots >= s.cfg.MaxReassemblies || !s.roomFor(key.label.peer(), len(u.data)) {
			// §4.1.1.2.3.4: no buffer space to perform reassembly.
			s.rejectSegment(now, key, u, params.ReturnCauseNetworkCongestion,
				fmt.Errorf("%w: no buffer space for reference %#06x", ErrReassembly, key.reference), res)
			return
		}
		segments := int(seg.RemainingSegments) + 1
		// The decoder owns an exact-length copy of each payload. Reserve
		// only slice headers for the segments still to come.
		p = &reassembly{
			key:           key,
			first:         *u,
			segments:      segments,
			parts:         make([][]byte, 1, segments),
			octets:        len(u.data),
			returnOnError: u.class.ReturnOnError,
		}
		p.parts[0] = u.data
		s.reassemblies[key] = p
		s.reassemblySlots++
		s.hold(key.label.peer(), len(u.data))
		p.timer = s.schedule(now.Add(s.cfg.ReassemblyTimeout), func(now time.Time, res *Result) {
			// §4.1.1.2.1 and §4.1.1.2.3.2: T(reassembly) expiry discards the
			// message and is an error in message transport.
			s.failReassembly(now, p, params.ReturnCauseErrorInMessageTransport,
				fmt.Errorf("%w: T(reassembly) expired for reference %#06x with %d of %d segments", ErrReassembly, key.reference, len(p.parts), p.segments), res)
		})
		return
	}

	if p == nil {
		// §4.1.1.2.2: no association is possible, the segment is discarded.
		// §4.1.1.2.3.2 names it an error in message transport, returned when
		// the segment asks for it.
		s.rejectSegment(now, key, u, params.ReturnCauseErrorInMessageTransport,
			fmt.Errorf("%w: segment for reference %#06x with no reassembly in progress", ErrReassembly, key.reference), res)
		return
	}
	p.returnOnError = p.returnOnError || u.class.ReturnOnError
	total := p.octets + len(u.data)
	expected := p.segments - len(p.parts) - 1
	switch {
	case !sameAddress(p.first.called, u.called) || seg.InSequenceDelivery != p.first.segmentation.InSequenceDelivery:
		// Q.714 §§4.1.1.1.2 and 4.1.1.2.2. Neither field is part of the
		// lookup key. Treat a conflict as corruption (§4.1.1.2.3.2).
		reason := fmt.Errorf("%w: conflicting destination or delivery option for reference %#06x", ErrReassembly, key.reference)
		s.failReassembly(now, p, params.ReturnCauseErrorInMessageTransport, reason, res)
		res.discardUnitdata(u, reason)
		return
	case int(seg.RemainingSegments) != expected:
		// §4.1.1.2.2: out of sequence or duplicate: return, discard.
		s.failReassembly(now, p, params.ReturnCauseErrorInMessageTransport,
			fmt.Errorf("%w: reference %#06x, segment with %d remaining, want %d", ErrReassembly, key.reference, seg.RemainingSegments, expected), res)
		res.discardUnitdata(u, fmt.Errorf("%w: out of sequence for reference %#06x", ErrReassembly, key.reference))
		return
	case total > p.segments*len(p.first.data):
		// §4.1.1.2.3.2: "the message length received exceeds the number of
		// segments times the length of the first segment".
		s.failReassembly(now, p, params.ReturnCauseErrorInMessageTransport,
			fmt.Errorf("%w: reference %#06x, %d octets exceed %d segments of %d octets", ErrReassembly, key.reference, total, p.segments, len(p.first.data)), res)
		res.discardUnitdata(u, fmt.Errorf("%w: segment too long for reference %#06x", ErrReassembly, key.reference))
		return
	case total > MaxLongData:
		// §4.1.1.2.3.1: reassembly of more than the maximum supported data
		// length, 3952 octets (clause 4, §4.1.1.1.1).
		s.failReassembly(now, p, params.ReturnCauseDestinationCannotPerformReassembly,
			fmt.Errorf("%w: reference %#06x, %d octets exceed %d", ErrReassembly, key.reference, total, MaxLongData), res)
		res.discardUnitdata(u, fmt.Errorf("%w: message too long for reference %#06x", ErrReassembly, key.reference))
		return
	case !s.roomFor(key.label.peer(), len(u.data)):
		// §4.1.1.2.3.4: no buffer space to perform reassembly.
		s.failReassembly(now, p, params.ReturnCauseNetworkCongestion,
			fmt.Errorf("%w: no buffer space for reference %#06x", ErrReassembly, key.reference), res)
		res.discardUnitdata(u, fmt.Errorf("%w: no buffer space for reference %#06x", ErrReassembly, key.reference))
		return
	}
	p.parts = append(p.parts, u.data)
	p.octets = total
	s.hold(key.label.peer(), len(u.data))
	if seg.RemainingSegments > 0 {
		return
	}

	// §4.1.1.2.2: the last segment completes the message.
	s.endReassembly(p)
	class := uint8(0)
	if p.first.segmentation.InSequenceDelivery {
		class = 1
	}
	res.Indications = append(res.Indications, &UnitdataIndication{
		RoutingLabel:        p.first.label,
		MessageType:         p.first.typ,
		CalledPartyAddress:  p.first.called,
		CallingPartyAddress: p.first.calling,
		Segmentation:        copySegmentation(p.first.segmentation),
		ProtocolClass:       class,
		ReturnOnError:       p.returnOnError,
		Importance:          p.first.importance,
		Data:                slices.Concat(p.parts...),
		Segments:            p.segments,
	})
}

// The records of failed messages keep their other segments, duplicates
// included, from another return for T(reassembly) (ITU-T Q.714 (05/01) §4.2:
// "only one XUDTS/LUDTS message will be sent"). A record is never ended early
// to make room: that would let its message be returned twice.

// rejectSegment runs the message return procedure for a segment of a message
// that has no process, its first segment refused or never received, and
// records the message as failed. When no record is left, the segment is
// discarded without a return.
func (s *Stack) rejectSegment(now time.Time, key reassemblyKey, u *unitdata, cause params.ReturnCause, reason error, res *Result) {
	if s.orphanRecords >= s.cfg.MaxReassemblies {
		res.discardUnitdata(u, fmt.Errorf("%w, not returned: no room to record the failed message", reason))
		return
	}
	s.reject(u, u.class.ReturnOnError, cause, reason, res)
	p := &reassembly{key: key, failed: true, orphan: true, firstKnown: u.segmentation.FirstSegment}
	if p.firstKnown {
		p.firstHash = s.segmentHash(u)
	}
	s.reassemblies[key] = p
	s.orphanRecords++
	p.timer = s.schedule(now.Add(s.cfg.ReassemblyTimeout), func(time.Time, *Result) { s.endReassembly(p) })
}

// failReassembly ends a process: it returns the first segment, with cause,
// when any of its segments asked for it (ITU-T Q.714 (05/01) §4.1.1.2.3), and
// the process becomes the record of its message in its own slot, so that
// every message admitted to reassembly is recorded.
func (s *Stack) failReassembly(now time.Time, p *reassembly, cause params.ReturnCause, reason error, res *Result) {
	s.reject(&p.first, p.returnOnError, cause, reason, res)
	s.hold(p.key.label.peer(), -p.octets)
	*p = reassembly{key: p.key, failed: true, firstKnown: true, firstHash: s.segmentHash(&p.first), timer: p.timer}
	s.stop(p.timer)
	p.timer = s.schedule(now.Add(s.cfg.ReassemblyTimeout), func(time.Time, *Result) { s.endReassembly(p) })
}

func (s *Stack) endReassembly(p *reassembly) {
	if s.reassemblies[p.key] != p {
		return
	}
	delete(s.reassemblies, p.key)
	if p.orphan {
		s.orphanRecords--
	} else {
		s.reassemblySlots--
		s.hold(p.key.label.peer(), -p.octets)
	}
	s.stop(p.timer)
}

// roomFor reports whether the processes can hold n more octets of user data
// from the signalling point peer: within MaxReassemblyOctets and
// MaxReassemblyOctetsPerPeer (ITU-T Q.714 (05/01) §4.1.1.2.3.4).
func (s *Stack) roomFor(peer reassemblyPeer, n int) bool {
	perPeer := s.cfg.MaxReassemblyOctetsPerPeer
	return s.reassemblyOctets+n <= s.cfg.MaxReassemblyOctets && (perPeer == 0 || s.peerOctets[peer]+n <= perPeer)
}

// hold accounts for n more octets of user data held for the signalling point
// peer, or fewer when n is negative.
func (s *Stack) hold(peer reassemblyPeer, n int) {
	s.reassemblyOctets += n
	if v := s.peerOctets[peer] + n; v != 0 {
		s.peerOctets[peer] = v
	} else {
		delete(s.peerOctets, peer)
	}
}
