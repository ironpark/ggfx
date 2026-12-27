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

package directx

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggfx/internal/graphics"
	"github.com/ironpark/ggfx/internal/graphicsdriver"
	"github.com/ironpark/ggfx/internal/shader"
)

func TestQuadVertexShaderHLSLMatchesNagaInterface(t *testing.T) {
	target := graphicsdriver.ShaderTarget{Language: graphicsdriver.ShaderLanguageHLSL, Version: 50}
	for _, tc := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("textures=%d", tc), func(t *testing.T) {
			vp, err := shader.VertexProgram(tc)
			if err != nil {
				t.Fatalf("VertexProgram(%d): %v", tc, err)
			}
			nagaVS, err := vp.VertexStage(target)
			if err != nil {
				t.Fatalf("VertexStage(HLSL): %v", err)
			}
			nagaSrc := string(nagaVS.Code)
			quadSrc := quadVertexShaderHLSL(tc)

			// Verify projection register offset matches shader.InternalUniforms.
			layout := shader.InternalUniforms(tc)
			if layout.Projection%4 != 0 {
				t.Fatalf("Projection dword %d not 16-byte aligned", layout.Projection)
			}
			wantPad := fmt.Sprintf("float4 _pad[%d];", layout.Projection/4)
			if !strings.Contains(quadSrc, wantPad) {
				t.Errorf("quad HLSL missing %q:\n%s", wantPad, quadSrc)
			}
			if tc == graphics.ShaderSrcImageCount && layout.Projection != graphics.ProjectionMatrixUniformDwordIndex {
				t.Fatalf("Projection dword %d != ProjectionMatrixUniformDwordIndex %d", layout.Projection, graphics.ProjectionMatrixUniformDwordIndex)
			}

			// Verify both shaders use register(b0), row_major float4x4, mul(vec, mat), and identical output semantics.
			for _, tok := range []string{
				"register(b0)",
				"row_major float4x4",
				"mul(",
				": LOC0;",
				": LOC1;",
				": LOC2;",
				": SV_Position;",
			} {
				if !strings.Contains(nagaSrc, tok) {
					t.Errorf("naga HLSL missing %q:\n%s", tok, nagaSrc)
				}
				if !strings.Contains(quadSrc, tok) {
					t.Errorf("quad HLSL missing %q:\n%s", tok, quadSrc)
				}
			}

			// Verify every output varying semantic and type matches naga's VertexOutput struct verbatim.
			wantOutputBlock := `    float2 src_pos : LOC0;
    float4 color : LOC1;
    float4 custom : LOC2;
    float4 position : SV_Position;`
			if !strings.Contains(nagaSrc, wantOutputBlock) {
				t.Errorf("naga HLSL VertexOutput block changed:\n%s", nagaSrc)
			}
			if !strings.Contains(quadSrc, wantOutputBlock) {
				t.Errorf("quad HLSL GgfxQuadOut block does not match naga:\n%s", quadSrc)
			}
		})
	}
}
