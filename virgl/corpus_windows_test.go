// Copyright 2026 The ggfx Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package virgl

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/gpu3d"
	"github.com/ironpark/ggfx/virgl/tgsi"
)

// corpusVariable names the file of the shader corpus. The file holds blocks that start with a line
// "=== shader N stage S". The TGSI text of the shader follows that line.
const corpusVariable = "GGFX_SHADER_CORPUS"

// corpusShader is one shader of the corpus.
type corpusShader struct {
	name string // the header line without its marks
	text string
}

// readCorpus returns the shaders of the corpus file at path.
func readCorpus(t *testing.T, path string) []corpusShader {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []corpusShader
	for _, block := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "=== ")[1:] {
		head, text, _ := strings.Cut(block, "\n")
		out = append(out, corpusShader{name: head, text: strings.TrimSpace(text) + "\n"})
	}
	if len(out) == 0 {
		t.Fatalf("%s holds no shader", path)
	}
	return out
}

// instWord finds the opcode of an instruction line.
var instWord = regexp.MustCompile(`(?m)^\s*\d+:\s+([A-Z0-9_]+)`)

// corpusOpcodes returns the opcodes of a TGSI text in sorted order, without the _SAT suffix.
func corpusOpcodes(text string) []string {
	seen := map[string]bool{}
	for _, m := range instWord.FindAllStringSubmatch(text, -1) {
		seen[strings.TrimSuffix(m[1], "_SAT")] = true
	}
	ops := make([]string, 0, len(seen))
	for op := range seen {
		ops = append(ops, op)
	}
	slices.Sort(ops)
	return ops
}

// corpusVaryings lists the semantics that a vertex output can send to a fragment input.
var corpusVaryings = map[string]bool{"GENERIC": true, "COLOR": true, "TEXCOORD": true, "FOG": true}

// corpusPartnerVS returns a vertex shader that writes each varying input of fs from its input 0.
func corpusPartnerVS(fs *tgsi.Shader) string {
	var b strings.Builder
	b.WriteString("VERT\nDCL IN[0]\nDCL OUT[0], POSITION\n")
	outs := 1
	for _, d := range fs.Decls {
		if d.File != tgsi.FileIn || !corpusVaryings[d.Semantic] {
			continue
		}
		for r := d.First; r <= d.Last; r++ {
			fmt.Fprintf(&b, "DCL OUT[%d], %s[%d]\n", outs, d.Semantic, d.SemIndex+r-d.First)
			outs++
		}
	}
	for i := range outs {
		fmt.Fprintf(&b, "  %d: MOV OUT[%d], IN[0]\n", i, i)
	}
	fmt.Fprintf(&b, "  %d: END\n", outs)
	return b.String()
}

// corpusPartnerFS is a fragment shader without inputs. It pairs with each vertex shader of the corpus.
const corpusPartnerFS = `FRAG
DCL OUT[0], COLOR
IMM[0] FLT32 {0, 0, 0, 1}
  0: MOV OUT[0], IMM[0]
  1: END
`

// corpusPair gives the parsed shader s a partner of the other stage.
func corpusPair(t *testing.T, s *tgsi.Shader) (vs, fs *tgsi.Shader) {
	t.Helper()
	if s.Vertex {
		return s, mustParseShader(t, corpusPartnerFS)
	}
	return mustParseShader(t, corpusPartnerVS(s)), s
}

// corpusMinCompiled is the number of shaders of the corpus file corpusFile that compile. The test
// fails when fewer shaders of that file compile. Another corpus file has no minimum.
const (
	corpusFile        = "shaders-g0k.txt"
	corpusMinCompiled = 113
)

// writerRefusals lists the reasons of the WGSL writer that refuse a shader that Parse accepts.
// Parse refuses flow control and derivatives itself, and each error of Parse counts as a refusal.
var writerRefusals = []string{
	"tgsi: the POSITION input needs the property FS_COORD_ORIGIN LOWER_LEFT",
}

// isWriterRefusal reports whether err holds one of writerRefusals.
func isWriterRefusal(err error) bool {
	for _, r := range writerRefusals {
		if strings.Contains(err.Error(), r) {
			return true
		}
	}
	return false
}

// corpusAttributes returns one RGBA32F attribute of buffer 0 for each input register of vs.
func corpusAttributes(vs *tgsi.Shader) []gpu3d.Attribute {
	var attrs []gpu3d.Attribute
	for _, d := range vs.Decls {
		if d.File != tgsi.FileIn {
			continue
		}
		for r := d.First; r <= d.Last; r++ {
			attrs = append(attrs, gpu3d.Attribute{Slot: r, Buffer: 0, Offset: 0, Format: gpu3d.FormatRGBA32F})
		}
	}
	return attrs
}

// lineMarks removes the line number and the quoted line of a parse error, so that equal reasons count together.
var lineMarks = regexp.MustCompile(`line \d+: | in ".*"$`)

// TestShaderCorpus translates each shader of the corpus with a partner stage and compiles the pair on
// WARP. An error of Parse or a reason of writerRefusals is a refusal. The test prints the reason and
// the opcodes of each refused shader. Each other shader must translate and compile. For corpusFile,
// at least corpusMinCompiled shaders must compile. The test skips without the corpus.
func TestShaderCorpus(t *testing.T) {
	path := os.Getenv(corpusVariable)
	if path == "" {
		t.Skipf("set %s to the path of a shader corpus", corpusVariable)
	}
	shaders := readCorpus(t, path)
	d := newWARP(t)
	compiled := 0
	reasons := map[string]int{}
	refuse := func(c corpusShader, err error) {
		reason := lineMarks.ReplaceAllString(err.Error(), "")
		reasons[reason]++
		t.Logf("refused %s: %s; opcodes %s", c.name, reason, strings.Join(corpusOpcodes(c.text), " "))
	}
	for _, c := range shaders {
		s, err := tgsi.Parse(c.text)
		if err != nil {
			refuse(c, err)
			continue
		}
		vs, fs := corpusPair(t, s)
		pair, err := translatePair(vs, fs, nil, nil)
		if err != nil && isWriterRefusal(err) {
			refuse(c, err)
			continue
		}
		if err != nil {
			t.Errorf("%s: Parse accepts the shader, but the translation fails: %v", c.name, err)
			continue
		}
		pipe, err := d.NewPipeline(gpu3d.PipelineDesc{
			VertexHLSL:    pair.vertexHLSL,
			FragmentHLSL:  pair.fragmentHLSL,
			VertexEntry:   pair.vertexEntry,
			FragmentEntry: pair.fragmentEntry,
			Attributes:    corpusAttributes(vs),
			Blend:         gpu3d.Blend{WriteMask: 15},
		})
		if err != nil {
			t.Errorf("%s: the decoder accepts the shader, but the compile fails: %v", c.name, err)
			continue
		}
		pipe.Close()
		compiled++
	}
	type count struct {
		reason string
		n      int
	}
	var list []count
	for r, n := range reasons {
		list = append(list, count{r, n})
	}
	slices.SortFunc(list, func(a, b count) int {
		if a.n != b.n {
			return b.n - a.n
		}
		return strings.Compare(a.reason, b.reason)
	})
	for _, c := range list {
		t.Logf("%d refused: %s", c.n, c.reason)
	}
	t.Logf("compiled %d of %d corpus shaders", compiled, len(shaders))
	if filepath.Base(path) == corpusFile && compiled < corpusMinCompiled {
		t.Errorf("compiled %d of %d corpus shaders, want at least %d", compiled, len(shaders), corpusMinCompiled)
	}
}
