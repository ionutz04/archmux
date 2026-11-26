// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"time"
)

// A minimal ISO 9660 writer with Rock Ridge names, enough for a cloud-init
// NoCloud seed (three small files in the root directory, volume label
// "cidata"). cloud-init needs the exact names "user-data", "meta-data"
// and "network-config", which plain ISO 9660 level 1 cannot express.

const isoSector = 2048

type isoFile struct {
	name string
	data []byte
}

// writeISO builds an image containing files in the root directory.
func writeISO(label string, files map[string][]byte) ([]byte, error) {
	var list []isoFile
	for n, d := range files {
		if n == "" || strings.ContainsAny(n, "/\\") || len(n) > 200 {
			return nil, fmt.Errorf("iso: invalid file name %q", n)
		}
		list = append(list, isoFile{name: n, data: d})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].name < list[j].name })

	const (
		pvdSector   = 16
		termSector  = 17
		lpathSector = 18
		mpathSector = 19
		rootSector  = 20
		firstData   = 21
	)
	now := time.Now().UTC()

	// layout file extents
	next := uint32(firstData)
	extents := make([]uint32, len(list))
	for i, f := range list {
		extents[i] = next
		next += sectors(len(f.data))
	}
	total := next

	// root directory
	var root bytes.Buffer
	rootRec := func(id byte, susp []byte) []byte {
		return dirRecord(rootSector, isoSector, now, 2, []byte{id}, susp)
	}
	// "." carries the SUSP indicator (SP) and the RRIP extension reference
	// (ER) so readers enable Rock Ridge.
	sp := []byte{'S', 'P', 7, 1, 0xBE, 0xEF, 0}
	root.Write(rootRec(0, append(sp, rrER()...)))
	root.Write(rootRec(1, nil))
	for i, f := range list {
		iso := isoName(f.name, i)
		rr := append(rrNM(f.name), rrPX(0o100444)...)
		root.Write(dirRecord(extents[i], uint32(len(f.data)), now, 0, []byte(iso), rr))
	}
	if root.Len() > isoSector {
		return nil, fmt.Errorf("iso: too many files for one directory sector")
	}

	img := make([]byte, int(total)*isoSector)
	// PVD
	pvd := img[pvdSector*isoSector : (pvdSector+1)*isoSector]
	pvd[0] = 1
	copy(pvd[1:], "CD001")
	pvd[6] = 1
	padSpace(pvd[8:40], "")
	padSpace(pvd[40:72], strings.ToUpper(label))
	both32(pvd[80:88], total)
	both16(pvd[120:124], 1)
	both16(pvd[124:128], 1)
	both16(pvd[128:132], isoSector)
	both32(pvd[132:140], 10)
	binary.LittleEndian.PutUint32(pvd[140:144], lpathSector)
	binary.BigEndian.PutUint32(pvd[148:152], mpathSector)
	copy(pvd[156:190], dirRecord(rootSector, isoSector, now, 2, []byte{0}, nil))
	padSpace(pvd[190:318], "")
	padSpace(pvd[318:446], "")
	padSpace(pvd[446:574], "ARCHMOX")
	padSpace(pvd[574:702], "ARCHMOX CLOUD-INIT")
	padSpace(pvd[702:739], "")
	padSpace(pvd[739:776], "")
	padSpace(pvd[776:813], "")
	copy(pvd[813:830], volDate(now))
	copy(pvd[830:847], volDate(now))
	copy(pvd[847:864], "0000000000000000\x00")
	copy(pvd[864:881], volDate(now))
	pvd[881] = 1
	// terminator
	term := img[termSector*isoSector:]
	term[0] = 255
	copy(term[1:], "CD001")
	term[6] = 1
	// path tables (one entry: the root)
	lp := img[lpathSector*isoSector:]
	lp[0] = 1
	binary.LittleEndian.PutUint32(lp[2:6], rootSector)
	binary.LittleEndian.PutUint16(lp[6:8], 1)
	mp := img[mpathSector*isoSector:]
	mp[0] = 1
	binary.BigEndian.PutUint32(mp[2:6], rootSector)
	binary.BigEndian.PutUint16(mp[6:8], 1)
	// root dir and files
	copy(img[rootSector*isoSector:], root.Bytes())
	for i, f := range list {
		copy(img[int(extents[i])*isoSector:], f.data)
	}
	return img, nil
}

func sectors(n int) uint32 {
	if n == 0 {
		return 1
	}
	return uint32((n + isoSector - 1) / isoSector)
}

// isoName makes a level-1 identifier; Rock Ridge carries the real name.
func isoName(name string, i int) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 8 {
			break
		}
	}
	return fmt.Sprintf("%s%d.;1", b.String(), i)
}

func dirRecord(extent, size uint32, t time.Time, flags byte, id []byte, susp []byte) []byte {
	n := 33 + len(id)
	if len(id)%2 == 0 {
		n++ // pad byte
	}
	rec := make([]byte, n+len(susp))
	rec[0] = byte(len(rec))
	both32(rec[2:10], extent)
	both32(rec[10:18], size)
	rec[18] = byte(t.Year() - 1900)
	rec[19] = byte(t.Month())
	rec[20] = byte(t.Day())
	rec[21] = byte(t.Hour())
	rec[22] = byte(t.Minute())
	rec[23] = byte(t.Second())
	rec[24] = 0
	rec[25] = flags
	both16(rec[28:32], 1)
	rec[32] = byte(len(id))
	copy(rec[33:], id)
	copy(rec[n:], susp)
	return rec
}

func rrNM(name string) []byte {
	b := []byte{'N', 'M', byte(5 + len(name)), 1, 0}
	return append(b, name...)
}

// rrER is the RRIP 1.09 extension reference record.
func rrER() []byte {
	// The canonical description/source texts would overflow the 255-byte
	// directory record (mkisofs moves them to a continuation area); short
	// strings are valid and readers only look at the identifier.
	id := "RRIP_1991A"
	desc := "ROCK RIDGE INTERCHANGE PROTOCOL"
	src := "ARCHMOX CLOUD-INIT SEED"
	b := []byte{'E', 'R', byte(8 + len(id) + len(desc) + len(src)), 1, byte(len(id)), byte(len(desc)), byte(len(src)), 1}
	b = append(b, id...)
	b = append(b, desc...)
	return append(b, src...)
}

func rrPX(mode uint32) []byte {
	b := make([]byte, 36)
	copy(b, []byte{'P', 'X', 36, 1})
	both32(b[4:12], mode)
	both32(b[12:20], 1)
	both32(b[20:28], 0)
	both32(b[28:36], 0)
	return b
}

func both16(b []byte, v uint16) {
	binary.LittleEndian.PutUint16(b[0:2], v)
	binary.BigEndian.PutUint16(b[2:4], v)
}

func both32(b []byte, v uint32) {
	binary.LittleEndian.PutUint32(b[0:4], v)
	binary.BigEndian.PutUint32(b[4:8], v)
}

func padSpace(b []byte, s string) {
	for i := range b {
		b[i] = ' '
	}
	copy(b, s)
}

func volDate(t time.Time) []byte {
	return []byte(t.Format("2006010215040500") + "\x00")
}
