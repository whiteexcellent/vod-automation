package cover

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const fixture = `{"version":2,"source":{"kind":"video","assetId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","seconds":12.5},"background":"#17251f","shade":50,"title":{"text":"sample","color":"#ffffff","size":86,"bold":true,"x":50,"y":45},"subtitle":{"text":"","color":"#ffffff","size":42,"bold":false,"x":50,"y":60},"logo":{"assetId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","x":88,"y":12,"width":18},"format":"jpg","filename":"cover","layers":[{"kind":"image","assetId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","x":20,"y":20,"width":40,"opacity":100,"rotation":-5}]}`

func TestCoverRecordStrictValidation(t *testing.T) {
	w := DraftWrite{ID: strings.Repeat("c", 32), Name: "cover", Template: fixture, Locks: []bool{true}}
	d, err := NewDraft(w, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(d.References) != 3 || d.References[0].Kind != "source_video" || d.References[1].Kind != "logo" || d.References[2].Kind != "layer_image" || d.References[1].ID != d.References[2].ID {
		t.Fatalf("ordered refs %+v", d.References)
	}
	b, _ := json.Marshal(d)
	if _, err = DecodeDraft(b); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(b), `"locks":[true]`, `"locks":[null]`, 1)
	if _, err = DecodeDraft([]byte(bad)); err == nil {
		t.Fatal("null lock accepted")
	}
	for _, v := range []string{strings.Replace(fixture, `"version":2`, `"version":2,"Version":2`, 1), strings.Replace(fixture, `"seconds":12.5`, `"seconds":null`, 1), strings.Replace(fixture, `"width":40`, `"width":101`, 1)} {
		if _, err = ParseDesign(v); err == nil {
			t.Fatalf("accepted %s", v)
		}
	}
	inputs := []Identity{}
	for _, r := range d.References {
		inputs = append(inputs, Identity{Reference: r, SHA256: strings.Repeat("a", 64), Bytes: 12})
	}
	if !ValidInputs(d, inputs) {
		t.Fatal("valid ordered inputs rejected")
	}
	inputs[1], inputs[2] = inputs[2], inputs[1]
	if ValidInputs(d, inputs) {
		t.Fatal("reordered input manifest accepted")
	}
}
