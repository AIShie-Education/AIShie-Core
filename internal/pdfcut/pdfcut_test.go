package pdfcut

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
)

func buildTestPDF(pageTexts []string, inheritMediaBox bool) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	var offs []int
	writeObj := func(num int, body string) {
		for len(offs) <= num {
			offs = append(offs, 0)
		}
		offs[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}

	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	var kids bytes.Buffer
	kids.WriteByte('[')
	pageStart := 4
	contentStart := pageStart + len(pageTexts)
	for i := range pageTexts {
		if i > 0 {
			kids.WriteByte(' ')
		}
		fmt.Fprintf(&kids, "%d 0 R", pageStart+i)
	}
	kids.WriteByte(']')

	pagesBody := fmt.Sprintf("<< /Type /Pages /Kids %s /Count %d", kids.String(), len(pageTexts))
	if inheritMediaBox {
		pagesBody += " /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >>"
	}
	pagesBody += " >>"
	writeObj(2, pagesBody)
	writeObj(3, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")

	for i, text := range pageTexts {
		cNum := contentStart + i
		pNum := pageStart + i
		pageDict := fmt.Sprintf("<< /Type /Page /Parent 2 0 R /Contents %d 0 R", cNum)
		if !inheritMediaBox {
			pageDict += " /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >>"
		}
		pageDict += " >>"
		writeObj(pNum, pageDict)

		stream := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", text)
		writeObj(cNum, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}

	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(offs))
	for i := 1; i < len(offs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offs), xrefPos)
	return buf.Bytes()
}

func TestInspectAndSliceMultiPage(t *testing.T) {
	pdf := buildTestPDF([]string{"Page one", "Page two", "Page three", "Page four"}, true)

	info, err := Inspect(context.Background(), pdf)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if info.Pages != 4 || info.Encrypted {
		t.Fatalf("Inspect = %+v, want {Pages:4 Encrypted:false}", info)
	}

	whole, err := Slice(context.Background(), pdf, 1, 4)
	if err != nil {
		t.Fatalf("Slice 1..4: %v", err)
	}
	if !bytes.Equal(whole, pdf) {
		t.Fatal("Slice 1..4 on unencrypted PDF should return original slice")
	}

	sub, err := Slice(context.Background(), pdf, 2, 3)
	if err != nil {
		t.Fatalf("Slice 2..3: %v", err)
	}
	subInfo, err := Inspect(context.Background(), sub)
	if err != nil {
		t.Fatalf("Inspect sliced 2..3: %v", err)
	}
	if subInfo.Pages != 2 {
		t.Fatalf("sliced Pages = %d, want 2", subInfo.Pages)
	}

	doc, err := openPDF(sub, newBudget(context.Background(), DefaultLimits()))
	if err != nil {
		t.Fatalf("openPDF sliced: %v", err)
	}
	pages, total := doc.pages(10)
	if total != 2 || len(pages) != 2 {
		t.Fatalf("parsed sliced pages = %d/%d, want 2/2", len(pages), total)
	}
	var gotTexts []string
	for _, pg := range pages {
		if pg.mediaBox == nil || pg.res == nil {
			t.Fatal("sliced page lost inherited MediaBox or Resources")
		}
		stm, ok := doc.resolve(pg.dict["Contents"]).(*pdfStream)
		if !ok {
			t.Fatal("sliced page Contents is not a stream")
		}
		dec, err := doc.decode(stm)
		if err != nil {
			t.Fatalf("decode sliced content: %v", err)
		}
		gotTexts = append(gotTexts, string(dec))
	}
	if !slices.Contains([]string{gotTexts[0]}, "BT /F1 12 Tf 72 720 Td (Page two) Tj ET") {
		t.Errorf("page 2 text = %q", gotTexts[0])
	}
	if !slices.Contains([]string{gotTexts[1]}, "BT /F1 12 Tf 72 720 Td (Page three) Tj ET") {
		t.Errorf("page 3 text = %q", gotTexts[1])
	}
}

func TestInspectErrors(t *testing.T) {
	if _, err := Inspect(context.Background(), []byte("plain text file")); !errors.Is(err, ErrNotPDF) {
		t.Fatalf("non-PDF err = %v, want ErrNotPDF", err)
	}
	if _, err := Inspect(context.Background(), []byte("%PDF-1.7\ngarbage")); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt PDF err = %v, want ErrCorrupt", err)
	}
	// Unsupported/encrypted handler V=4 Standard without valid empty-pw keys.
	encPDF := []byte("%PDF-1.7\n" +
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n" +
		"2 0 obj\n<< /Type /Pages /Kids [] /Count 0 >>\nendobj\n" +
		"3 0 obj\n<< /Filter /Standard /V 4 /R 4 /O (0123456789abcdef0123456789abcdef) /U (0123456789abcdef0123456789abcdef) /P -4 /StrF /StdCF /StmF /StdCF >>\nendobj\n" +
		"trailer\n<< /Size 4 /Root 1 0 R /Encrypt 3 0 R >>\n%%EOF\n")
	if _, err := Inspect(context.Background(), encPDF); !errors.Is(err, ErrEncrypted) {
		t.Fatalf("encrypted PDF err = %v, want ErrEncrypted", err)
	}
}

func TestRC4CryptVector(t *testing.T) {
	// RFC 6229 Appendix A.1 test vector (40-bit key, initial keystream).
	got := rc4Crypt([]byte{0x01, 0x02, 0x03, 0x04, 0x05}, make([]byte, 8))
	want := []byte{0xb2, 0x39, 0x63, 0x05, 0xf0, 0x3d, 0xc0, 0x27}
	if !bytes.Equal(got, want) {
		t.Fatalf("rc4Crypt = %x, want %x", got, want)
	}
}
