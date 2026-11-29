package pdfcut

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
)

// buildSlice serializes pages into a minimal self-contained PDF 1.7 document,
// decrypting/recompressing streams and omitting unreferenced objects and
// cross-page structural links.
func (d *pdfDoc) buildSlice(pages []pdfPage) ([]byte, error) {
	const (
		catalogObj = 1
		pagesObj   = 2
	)
	pageStart := 3
	nextObj := pageStart + len(pages)

	remap := map[int]int{}
	var copiedOrder []int
	var queue []int

	// Materialize selected pages with inherited attributes and strip
	// structure/annotation back-pointers that would pull in unselected pages.
	pageDicts := make([]pdfDict, len(pages))
	kids := make(pdfArray, len(pages))
	for i, pg := range pages {
		pd := pdfDict{}
		for k, v := range pg.dict {
			switch k {
			case "Parent", "StructParents", "B", "AA":
				continue
			case "Annots":
				if cleaned := d.filterPageAnnots(v); len(cleaned) > 0 {
					pd[k] = cleaned
				}
				continue
			}
			pd[k] = v
		}
		pd["Type"] = pdfName("Page")
		if pg.res != nil {
			pd["Resources"] = pg.res
		}
		if pg.mediaBox != nil {
			pd["MediaBox"] = pg.mediaBox
		}
		if pg.cropBox != nil {
			pd["CropBox"] = pg.cropBox
		}
		if pg.rotate != nil {
			pd["Rotate"] = pg.rotate
		}
		pageDicts[i] = pd
		kids[i] = pdfRef{num: pageStart + i, gen: 0}
		collectRefs(pd, &queue)
	}

	// Collect transitively reachable indirect objects, skipping Page/Pages nodes
	// so cross-references cannot pull unselected pages into the slice.
	for len(queue) > 0 {
		oldNum := queue[0]
		queue = queue[1:]
		if _, seen := remap[oldNum]; seen {
			continue
		}
		obj := d.load(oldNum)
		if d.err != nil {
			return nil, d.err
		}
		if obj == nil {
			remap[oldNum] = 0
			continue
		}
		if dict, ok := obj.(pdfDict); ok {
			if t := asName(dict["Type"]); t == "Page" || t == "Pages" || t == "Catalog" {
				remap[oldNum] = 0
				continue
			}
		}
		remap[oldNum] = nextObj
		nextObj++
		copiedOrder = append(copiedOrder, oldNum)
		collectRefs(obj, &queue)
	}

	var out bytes.Buffer
	out.WriteString("%PDF-1.7\n%\xE2\xE3\xCF\xD3\n")
	offsets := make([]int, nextObj)

	writeIndirect := func(num int, v any) {
		offsets[num] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n", num)
		writeObject(&out, v)
		out.WriteString("\nendobj\n")
	}

	writeIndirect(catalogObj, pdfDict{
		"Type":  pdfName("Catalog"),
		"Pages": pdfRef{num: pagesObj, gen: 0},
	})
	writeIndirect(pagesObj, pdfDict{
		"Type":  pdfName("Pages"),
		"Kids":  kids,
		"Count": len(pages),
	})
	for i, pd := range pageDicts {
		rewritten, _ := rewriteRefs(pd, remap).(pdfDict)
		rewritten["Parent"] = pdfRef{num: pagesObj, gen: 0}
		writeIndirect(pageStart+i, rewritten)
	}
	for _, oldNum := range copiedOrder {
		newNum := remap[oldNum]
		if newNum == 0 {
			continue
		}
		obj := d.load(oldNum)
		if stm, ok := obj.(*pdfStream); ok {
			rebuilt, err := d.rebuildStream(stm)
			if err != nil {
				return nil, err
			}
			writeIndirect(newNum, rewriteStreamRefs(rebuilt, remap))
			continue
		}
		writeIndirect(newNum, rewriteRefs(obj, remap))
	}

	xrefOff := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n", nextObj)
	out.WriteString("0000000000 65535 f \n")
	for i := 1; i < nextObj; i++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[i])
	}
	out.WriteString("trailer\n")
	writeObject(&out, pdfDict{
		"Size": nextObj,
		"Root": pdfRef{num: catalogObj, gen: 0},
	})
	fmt.Fprintf(&out, "\nstartxref\n%d\n%%%%EOF\n", xrefOff)
	return out.Bytes(), nil
}

// filterPageAnnots drops link annotations and back-pointers that reach out of
// the page into other pages or actions.
func (d *pdfDoc) filterPageAnnots(v any) pdfArray {
	arr := d.array(v)
	if len(arr) == 0 {
		return nil
	}
	var kept pdfArray
	for _, item := range arr {
		dict := d.dict(item)
		if dict == nil {
			continue
		}
		if asName(dict["Subtype"]) == "Link" {
			continue
		}
		cleaned := pdfDict{}
		for k, val := range dict {
			if k == "P" || k == "Dest" || k == "A" || k == "AA" || k == "Popup" || k == "IRT" {
				continue
			}
			cleaned[k] = val
		}
		kept = append(kept, cleaned)
	}
	return kept
}

func (d *pdfDoc) rebuildStream(s *pdfStream) (*pdfStream, error) {
	decoded, err := d.decode(s)
	if err == nil {
		compressed, cerr := compressZlib(decoded)
		nd := maps.Clone(s.dict)
		delete(nd, "DecodeParms")
		delete(nd, "Crypt")
		if cerr == nil && len(compressed) < len(decoded) {
			nd["Filter"] = pdfName("FlateDecode")
			nd["Length"] = len(compressed)
			return &pdfStream{dict: nd, raw: compressed}, nil
		}
		delete(nd, "Filter")
		nd["Length"] = len(decoded)
		return &pdfStream{dict: nd, raw: decoded}, nil
	}
	if !errors.Is(err, errImageData) && d.crypt != nil {
		return nil, err
	}
	raw := s.raw
	if d.crypt != nil && asName(s.dict["Type"]) != "XRef" && !slices.Contains(d.names(s.dict["Filter"]), "Crypt") {
		raw = d.crypt.stream(raw, s.num, s.gen, asName(s.dict["Type"]) == "Metadata")
	}
	nd := maps.Clone(s.dict)
	nd["Length"] = len(raw)
	return &pdfStream{dict: nd, raw: raw}, nil
}

func compressZlib(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func collectRefs(v any, queue *[]int) {
	switch x := v.(type) {
	case pdfRef:
		*queue = append(*queue, x.num)
	case pdfArray:
		for _, item := range x {
			collectRefs(item, queue)
		}
	case pdfDict:
		for k, val := range x {
			if k == "Length" {
				if _, ok := val.(pdfRef); ok {
					continue
				}
			}
			collectRefs(val, queue)
		}
	case *pdfStream:
		collectRefs(x.dict, queue)
	}
}

func rewriteRefs(v any, remap map[int]int) any {
	switch x := v.(type) {
	case pdfRef:
		newNum := remap[x.num]
		if newNum == 0 {
			return nil
		}
		return pdfRef{num: newNum, gen: 0}
	case pdfArray:
		out := make(pdfArray, len(x))
		for i, item := range x {
			out[i] = rewriteRefs(item, remap)
		}
		return out
	case pdfDict:
		out := make(pdfDict, len(x))
		for k, val := range x {
			out[k] = rewriteRefs(val, remap)
		}
		return out
	default:
		return v
	}
}

func rewriteStreamRefs(s *pdfStream, remap map[int]int) *pdfStream {
	nd, _ := rewriteRefs(s.dict, remap).(pdfDict)
	return &pdfStream{dict: nd, raw: s.raw}
}

func writeObject(buf *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case int:
		buf.WriteString(strconv.Itoa(x))
	case float64:
		buf.WriteString(strconv.FormatFloat(x, 'f', -1, 64))
	case pdfName:
		writeName(buf, string(x))
	case pdfString:
		writeString(buf, string(x))
	case pdfKeyword:
		buf.WriteString(string(x))
	case pdfRef:
		if x.num <= 0 {
			buf.WriteString("null")
			return
		}
		fmt.Fprintf(buf, "%d 0 R", x.num)
	case pdfArray:
		buf.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				buf.WriteByte(' ')
			}
			writeObject(buf, item)
		}
		buf.WriteByte(']')
	case pdfDict:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, string(k))
		}
		slices.Sort(keys)
		buf.WriteString("<<")
		for _, k := range keys {
			val := x[pdfName(k)]
			if val == nil {
				continue
			}
			buf.WriteByte(' ')
			writeName(buf, k)
			buf.WriteByte(' ')
			writeObject(buf, val)
		}
		buf.WriteString(" >>")
	case *pdfStream:
		dictCopy := maps.Clone(x.dict)
		dictCopy["Length"] = len(x.raw)
		writeObject(buf, dictCopy)
		buf.WriteString("\nstream\n")
		buf.Write(x.raw)
		buf.WriteString("\nendstream")
	default:
		buf.WriteString("null")
	}
}

func writeName(buf *bytes.Buffer, s string) {
	buf.WriteByte('/')
	for i := range len(s) {
		c := s[i]
		if c < 0x21 || c > 0x7e || isDelim(c) || c == '#' {
			fmt.Fprintf(buf, "#%02X", c)
		} else {
			buf.WriteByte(c)
		}
	}
}

func writeString(buf *bytes.Buffer, s string) {
	buf.WriteByte('<')
	for i := range len(s) {
		fmt.Fprintf(buf, "%02X", s[i])
	}
	buf.WriteByte('>')
}
