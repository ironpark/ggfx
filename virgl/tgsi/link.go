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

package tgsi

import (
	"fmt"
	"sort"
)

// maxInputLocation is the largest index of a vertex IN register.
const maxInputLocation = 15

// maxVaryings is the largest number of varyings that one vertex shader writes.
const maxVaryings = 16

// maxRegisters is the largest number of IN, OUT, TEMP, and ADDR registers of one shader, together.
const maxRegisters = 1024

// Link is one varying of a vertex shader, or one fragment input that reads it.
// Location is the position of the varying in the output structure of the vertex shader.
type Link struct {
	Semantic string
	Index    int
	Location int
}

// Linkage pairs the varyings of a vertex shader with the fragment inputs.
// Vertex has one entry for each varying that the vertex shader writes.
// Fragment has one entry for each linked fragment input.
type Linkage struct{ Vertex, Fragment []Link }

// varyingRank orders the semantics that become varyings. A lower rank gets lower locations.
var varyingRank = map[string]int{"GENERIC": 0, "COLOR": 1, "TEXCOORD": 2, "FOG": 3}

// ignoredVertexOutputs lists the vertex outputs that are declared but never sent.
var ignoredVertexOutputs = map[string]bool{"PSIZE": true, "EDGEFLAG": true, "CLIPVERTEX": true, "BCOLOR": true}

// sigReg is one register of a declared range, with the semantic of its declaration.
type sigReg struct {
	reg      int
	semantic string
	index    int
	interp   string
}

// sigKey names one semantic with its index.
type sigKey struct {
	semantic string
	index    int
}

// registers lists the registers of file in declaration order.
// A register of a range gets the semantic index that follows the previous register.
// A nil shader has no registers.
func registers(s *Shader, file File) []sigReg {
	if s == nil {
		return nil
	}
	var out []sigReg
	for _, d := range s.Decls {
		if d.File != file {
			continue
		}
		for r := d.First; r <= d.Last; r++ {
			out = append(out, sigReg{
				reg:      r,
				semantic: d.Semantic,
				index:    d.SemIndex + r - d.First,
				interp:   d.Interp,
			})
		}
	}
	return out
}

// isVarying reports whether a semantic becomes a varying.
func isVarying(semantic string) bool {
	_, ok := varyingRank[semantic]
	return ok
}

// lessVarying orders varyings by semantic rank, then by semantic index.
func lessVarying(a, b sigReg) bool {
	if ra, rb := varyingRank[a.semantic], varyingRank[b.semantic]; ra != rb {
		return ra < rb
	}
	return a.index < b.index
}

// varyingOuts returns the OUT registers with a varying semantic, in location order.
// Entry i of the result has location i.
func varyingOuts(s *Shader) []sigReg {
	var outs []sigReg
	for _, r := range registers(s, FileOut) {
		if isVarying(r.semantic) {
			outs = append(outs, r)
		}
	}
	sort.SliceStable(outs, func(i, j int) bool { return lessVarying(outs[i], outs[j]) })
	return outs
}

// Links returns the varyings that a vertex shader writes, in location order.
// A declared OUT register with a varying semantic counts as written, even when no instruction writes it.
func Links(s *Shader) []Link {
	outs := varyingOuts(s)
	if len(outs) == 0 {
		return nil
	}
	links := make([]Link, len(outs))
	for i, r := range outs {
		links[i] = Link{Semantic: r.semantic, Index: r.index, Location: i}
	}
	return links
}

// LinkStages pairs the varyings of vs with the inputs of fs.
// A CONSTANT input is refused, because Direct3D 11 and Mesa pick different vertices for it.
func LinkStages(vs, fs *Shader) (Linkage, error) {
	if err := requireStage(vs, true, "LinkStages"); err != nil {
		return Linkage{}, err
	}
	if err := requireStage(fs, false, "LinkStages"); err != nil {
		return Linkage{}, err
	}
	if err := validateVertex(vs); err != nil {
		return Linkage{}, err
	}
	if err := validateFragmentInputs(fs); err != nil {
		return Linkage{}, err
	}
	vertex := Links(vs)
	return Linkage{Vertex: vertex, Fragment: linkedInputs(fs, vertex)}, nil
}

// linkedInputs returns the fragment inputs that read a varying of vertex, in location order.
// POSITION and an input without a varying are not linked.
func linkedInputs(fs *Shader, vertex []Link) []Link {
	var out []Link
	for _, r := range registers(fs, FileIn) {
		if i := findLink(vertex, r.semantic, r.index); i >= 0 {
			out = append(out, Link{Semantic: r.semantic, Index: r.index, Location: vertex[i].Location})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Location < out[j].Location })
	return out
}

// findLink returns the position of the link with the semantic and index, or -1.
func findLink(links []Link, semantic string, index int) int {
	for i, l := range links {
		if l.Semantic == semantic && l.Index == index {
			return i
		}
	}
	return -1
}

// sameLinks reports whether a and b hold the same links in the same order.
func sameLinks(a, b []Link) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// validateLinkage refuses a vertex varying with a semantic that is not a varying,
// or with a location outside 0 to 15.
func validateLinkage(l Linkage) error {
	for _, v := range l.Vertex {
		if !isVarying(v.Semantic) {
			return fmt.Errorf("tgsi: link %s[%d] is not a varying semantic", v.Semantic, v.Index)
		}
		if v.Location < 0 || v.Location >= maxVaryings {
			return fmt.Errorf("tgsi: link %s[%d] has location %d, want 0 to %d",
				v.Semantic, v.Index, v.Location, maxVaryings-1)
		}
	}
	return nil
}

// requireStage returns an error when s is nil or when its stage is not the wanted one.
func requireStage(s *Shader, vertex bool, caller string) error {
	want := stageName(vertex)
	if s == nil {
		return fmt.Errorf("tgsi: %s needs a %s shader, got nil", caller, want)
	}
	if s.Vertex != vertex {
		return fmt.Errorf("tgsi: %s needs a %s shader, got %s", caller, want, stageName(s.Vertex))
	}
	return nil
}

// stageName returns the TGSI name of a stage.
func stageName(vertex bool) string {
	if vertex {
		return "VERT"
	}
	return "FRAG"
}

// validateVertex refuses a vertex shader that the writers cannot send.
func validateVertex(s *Shader) error {
	if err := validateSystemValues(s); err != nil {
		return err
	}
	if err := validateVertexInputs(s); err != nil {
		return err
	}
	return validateVertexOutputs(s)
}

// validateRegisterCount refuses a shader with more than 1024 IN, OUT, TEMP, and ADDR registers together.
func validateRegisterCount(s *Shader) error {
	n := 0
	for _, d := range s.Decls {
		if d.File == FileIn || d.File == FileOut || d.File == FileTemp || d.File == FileAddr {
			n += d.Last - d.First + 1
		}
	}
	if n > maxRegisters {
		return fmt.Errorf("tgsi: %d registers, the limit is %d", n, maxRegisters)
	}
	return nil
}

// validateSystemValues refuses every SV register. The writers do not support system values.
func validateSystemValues(s *Shader) error {
	for _, d := range s.Decls {
		if d.File == FileSysVal {
			return fmt.Errorf("tgsi: system value SV[%d] with semantic %s is not supported", d.First, d.Semantic)
		}
	}
	return nil
}

// validateVertexInputs refuses an IN register above location 15.
func validateVertexInputs(s *Shader) error {
	for _, d := range s.Decls {
		if d.File == FileIn && d.Last > maxInputLocation {
			return fmt.Errorf("tgsi: IN[%d] is above location %d", max(d.First, maxInputLocation+1), maxInputLocation)
		}
	}
	return nil
}

// validateVertexOutputs refuses an output that the vertex writer cannot send.
// It also requires exactly one POSITION[0] and at most 16 varyings.
func validateVertexOutputs(s *Shader) error {
	positions := 0
	seen := make(map[sigKey]bool)
	for _, r := range registers(s, FileOut) {
		switch {
		case r.semantic == "":
			return fmt.Errorf("tgsi: OUT[%d] has no semantic", r.reg)
		case r.semantic == "POSITION":
			if r.index != 0 {
				return fmt.Errorf("tgsi: POSITION[%d] is not supported in a vertex shader", r.index)
			}
			positions++
		case ignoredVertexOutputs[r.semantic]:
		case isVarying(r.semantic):
			key := sigKey{r.semantic, r.index}
			if seen[key] {
				return fmt.Errorf("tgsi: %s[%d] is declared twice", r.semantic, r.index)
			}
			seen[key] = true
		default:
			return fmt.Errorf("tgsi: OUT semantic %s is not supported in a vertex shader", r.semantic)
		}
	}
	if positions != 1 {
		return fmt.Errorf("tgsi: POSITION[0] must be declared once, found %d", positions)
	}
	if n := len(varyingOuts(s)); n > maxVaryings {
		return fmt.Errorf("tgsi: %d varyings, at most %d", n, maxVaryings)
	}
	return nil
}

// validateFragmentInputs refuses an input that the fragment writer cannot link.
func validateFragmentInputs(s *Shader) error {
	if err := validateSystemValues(s); err != nil {
		return err
	}
	seen := make(map[sigKey]bool)
	for _, r := range registers(s, FileIn) {
		if err := validateFragmentInput(r); err != nil {
			return err
		}
		key := sigKey{r.semantic, r.index}
		if seen[key] {
			return fmt.Errorf("tgsi: %s[%d] is declared twice", r.semantic, r.index)
		}
		seen[key] = true
	}
	return nil
}

// validateFragmentInput refuses an input without a semantic, an unsupported semantic,
// or an interpolation that the writers do not support. The interpolation of POSITION is ignored.
// A bare COLOR interpolation counts as PERSPECTIVE, so it passes.
func validateFragmentInput(r sigReg) error {
	switch {
	case r.semantic == "":
		return fmt.Errorf("tgsi: IN[%d] has no semantic", r.reg)
	case r.semantic == "POSITION":
		if r.index != 0 {
			return fmt.Errorf("tgsi: POSITION[%d] input is not supported", r.index)
		}
		return nil
	case !isVarying(r.semantic):
		return fmt.Errorf("tgsi: IN semantic %s is not supported", r.semantic)
	}
	if r.interp == "LINEAR" || r.interp == "CONSTANT" {
		return fmt.Errorf("tgsi: IN[%d] interpolation %s is not supported", r.reg, r.interp)
	}
	return nil
}
