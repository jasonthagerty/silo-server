package hls

import (
	"encoding/binary"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// keyGate holds back the input of an H.265 copy until a picture a player can
// begin at, with its parameter sets. FFmpeg cannot write an init file without
// them, and gives up when it does not find them soon. A new reader of the
// ring begins at such a picture, so its first packets open the gate. After a
// jump of the clock, as when a source was redialed, the input goes on from the
// middle of a group of pictures.
//
// With AC-4 it also waits for sound. AC-4 is decoded only from one of its own
// starts on, about one a second, and a broadcast sends the one for a keyframe up
// to two seconds ahead of it: a reader that begins at the keyframe has missed it,
// and its first segment can have no sound. So the gate opens at a picture whose
// start it has seen, and passes the sound from there on. Until FFmpeg has looked at
// its input (-analyzeduration) it gives it that in step with the picture: sound
// that is a second ahead would end the look before a picture was read. H.264 and
// MPEG-2 have no such gate: no station is known to send AC-4 with them.
type keyGate struct {
	open bool
	// waited is how long input has been arriving, up to the last block, at
	// last.
	waited time.Duration
	last   time.Time
	tables mpegts.Tables
	video  videoWatch
	// held is the access unit being read, behind the program tables.
	held []byte

	// withSound is a gate that waits for AC-4. sound is the packets of it since
	// the first of starts, the ones of the last soundKept.
	withSound bool
	sound     []byte
	starts    []soundStart
	// soundPTS is the time of the last sound, -1 before any.
	soundPTS int64
	// While settling, at most until waited is settleBy, late is the sound held
	// until the picture is at its time, first the time of the first picture and
	// seen of the last one.
	settling    bool
	settleBy    time.Duration
	late        []timedPacket
	first, seen int64
	// always is a gate that opens where it is when no picture came in time: the
	// input of a conversion, which can begin anywhere.
	always bool
}

// soundStart is a frame of AC-4 that decoding can begin at: its time, and where
// in the sound kept it is.
type soundStart struct {
	pts int64
	at  int
}

type timedPacket struct {
	pts int64
	pkt []byte
}

const (
	// keyGateWait is how much of a stream a copy waits for its first picture:
	// more than the widest gap between keyframes a copy is cut at.
	keyGateWait = 2 * copyTargetMax * time.Second
	// keyGatePause is the longest wait for a block that counts whole: a
	// source that is away longer has sent nothing a keyframe could be in.
	keyGatePause = 2 * time.Second
	// maxHeldUnit bounds one access unit.
	maxHeldUnit = 16 << 20
	// soundGateWait is how much of a stream is waited for a picture with sound
	// beside it. Then one without does, and a conversion soon goes without any.
	soundGateWait     = 4 * time.Second
	conversionKeyWait = 6 * time.Second
	// A start of the sound is beside a picture from beforePicture ahead of it to
	// afterPicture behind, which leaves sound in a segment of two seconds.
	beforePicture = pcrHz / 5
	afterPicture  = pcrHz / 2
	// soundKept is how far ahead of its picture sound may be sent, and
	// maxHeldSound bounds what is kept of it.
	soundKept    = 5 * pcrHz
	maxHeldSound = 1 << 20
	// settleFor is how long sound is given in step: more than FFmpeg looks at.
	// settleWait bounds it when the picture stops.
	settleFor  = pcrHz * 3 / 2
	settleWait = 3 * time.Second
)

func newKeyGate() *keyGate {
	return &keyGate{last: time.Now(), video: gatherWatch()}
}

// newAC4Gate is the gate of a stream of H.265 with AC-4: of a copy, or of a
// conversion.
func newAC4Gate(converted bool) *keyGate {
	g := newKeyGate()
	g.withSound, g.always, g.soundPTS = true, converted, -1
	return g
}

func gatherWatch() videoWatch {
	w := newVideoWatch(codecHEVC)
	w.gather = true
	return w
}

// pass is what of the block goes on to FFmpeg: nothing while the gate is
// shut, and all of it once it is open.
func (g *keyGate) pass(block []byte) []byte {
	if g.settling {
		return g.settle(nil, block)
	}
	if g.open {
		return block
	}
	for off := 0; off+188 <= len(block); off += 188 {
		if g.packet(block[off : off+188]) {
			g.open = true
			out, sound := g.held, g.sound
			g.held, g.sound, g.starts = nil, nil, nil
			if len(sound) == 0 {
				return slices.Concat(out, block[off+188:])
			}
			g.settling, g.first, g.seen = true, g.video.pts, g.video.pts
			g.settleBy = g.waited + settleWait
			return g.settle(g.settle(out, sound), block[off+188:])
		}
	}
	return nil
}

// settle adds packets to out, sound only as far as the picture has come.
func (g *keyGate) settle(out, packets []byte) []byte {
	if !g.settling {
		return append(out, packets...)
	}
	for off := 0; off+188 <= len(packets); off += 188 {
		pkt := packets[off : off+188]
		payload := pkt[payloadOf(pkt):]
		pts, back := int64(-1), false
		if pkt[1]&0x40 != 0 {
			pts = pesTime(payload)
		}
		switch uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2]) {
		case g.tables.Current.Audio.PID:
			if pts >= 0 {
				g.soundPTS = pts
			}
			g.late = append(g.late, timedPacket{g.soundPTS, slices.Clone(pkt)})
		case g.tables.Current.Video.PID:
			out = append(out, pkt...)
			if pts >= 0 {
				back = clockDelta(g.first, pts) < -pcrBackTolerance // the clock jumped
				if clockDelta(g.seen, pts) > 0 {
					g.seen = pts
				}
			}
		default:
			out = append(out, pkt...)
		}
		done := back || g.waited > g.settleBy || clockDelta(g.first, g.seen) >= settleFor || len(g.late)*188 > maxHeldSound
		due := 0
		for due < len(g.late) && (done || clockDelta(g.seen, g.late[due].pts) <= 0) {
			out = append(out, g.late[due].pkt...)
			due++
		}
		g.late = g.late[due:]
		if done {
			g.settling, g.late = false, nil
			return append(out, packets[off+188:]...)
		}
	}
	return out
}

// payloadOf is where the payload of a packet begins: 188 for none.
func payloadOf(pkt []byte) int {
	switch {
	case pkt[3]&0x10 == 0:
		return 188
	case pkt[3]&0x20 != 0:
		return min(188, 5+int(pkt[4]))
	}
	return 4
}

// overdue takes the arrival of a block, and reports a gate that has let too
// much of a stream go by.
func (g *keyGate) overdue(now time.Time) bool {
	g.waited += min(now.Sub(g.last), keyGatePause)
	g.last = now
	if g.always && !g.open && g.waited > conversionKeyWait {
		g.open, g.held, g.sound, g.starts = true, nil, nil, nil
	}
	return !g.open && g.waited > keyGateWait
}

// packet takes one packet, and reports whether it completes what a player
// needs to begin.
func (g *keyGate) packet(pkt []byte) bool {
	if pkt[0] != tsSync {
		return false
	}
	pusi := pkt[1]&0x40 != 0
	pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
	payload := payloadOf(pkt)
	if g.withSound && g.tables.Current.Audio.Codec == codecAC4 && pid == g.tables.Current.Audio.PID {
		g.gatherSound(pusi, pkt, pkt[payload:])
		// It may be the sound a picture already held has waited for.
		return g.held != nil && g.complete()
	}
	video := pid == g.tables.Current.Video.PID && g.tables.Current.Number != 0
	if video && pusi && (g.held == nil || g.video.sawPicture) || len(g.held) > maxHeldUnit {
		// A new access unit: the one before was no start.
		g.held = slices.Clone(g.tables.Head())
		g.video = gatherWatch()
	}
	if g.held != nil {
		g.held = append(g.held, pkt...)
	}
	if payload >= 188 || g.tables.Read(pid, pusi, pkt, pkt[payload:]) || !video {
		return false
	}
	g.video.payload(pusi, pkt[payload:])
	return g.complete()
}

// complete reports a picture held that a player can begin at, with its sound.
func (g *keyGate) complete() bool {
	if !g.video.sawIDR || !g.video.hasSets() {
		return false
	}
	if !g.withSound {
		return true
	}
	for _, start := range g.starts {
		apart := clockDelta(g.video.pts, start.pts)
		if apart < -beforePicture {
			continue
		}
		if apart > afterPicture && g.waited <= soundGateWait {
			return false
		}
		g.sound = g.sound[start.at:]
		return true
	}
	// Sound that is behind the picture has its start yet to come.
	if g.soundPTS >= 0 && clockDelta(g.video.pts, g.soundPTS) < 0 || g.waited > soundGateWait {
		g.sound = nil
		return true
	}
	return false
}

// gatherSound keeps the packets of AC-4 from the first start on that a picture to
// come can be beside.
func (g *keyGate) gatherSound(pusi bool, pkt, payload []byte) {
	if len(g.sound) > maxHeldSound {
		g.sound, g.starts = nil, nil
	}
	if pts := pesTime(payload); pusi && pts >= 0 {
		g.soundPTS = pts
	}
	if pusi && len(payload) > 9 && len(payload) > 9+int(payload[8]) && ac4Start(payload[9+int(payload[8]):]) {
		if pts := pesTime(payload); pts >= 0 {
			old := 0
			for old < len(g.starts) {
				if ago := clockDelta(g.starts[old].pts, pts); ago >= 0 && ago <= soundKept {
					break
				}
				old++
			}
			from := len(g.sound)
			if old < len(g.starts) {
				from = g.starts[old].at
			}
			g.sound, g.starts = slices.Delete(g.sound, 0, from), slices.Delete(g.starts, 0, old)
			for i := range g.starts {
				g.starts[i].at -= from
			}
			g.starts = append(g.starts, soundStart{pts, len(g.sound)})
		}
	}
	if len(g.starts) > 0 {
		g.sound = append(g.sound, pkt...)
	}
}

// ac4Start reports a frame of AC-4 that decoding can begin at: a sync frame
// (ETSI TS 103 190-1, annex G) whose table of contents (4.2.3.1) has
// b_iframe_global set.
func ac4Start(es []byte) bool {
	if len(es) < 4 || es[0] != 0xAC || es[1]&0xFE != 0x40 {
		return false
	}
	toc := es[4:]
	if es[2] == 0xFF && es[3] == 0xFF { // the size is in three more bytes
		toc = toc[min(3, len(toc)):]
	}
	if len(toc) < 4 || toc[0]>>6 == 3 { // a later version, of another layout
		return false
	}
	bits := binary.BigEndian.Uint32(toc)
	at := 2 + 10 // bitstream_version, sequence_counter
	bit := func(n int) uint32 { at += n; return bits << (at - n) >> (32 - n) }
	if bit(1) == 1 && bit(3) > 0 { // b_wait_frames, wait_frames
		bit(2)
	}
	bit(1 + 4) // fs_index, frame_rate_index
	return bit(1) == 1
}
