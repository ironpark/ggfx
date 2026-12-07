// Copyright 2023 The Ebitengine Authors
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
	"github.com/ironpark/ggfx/internal/graphicsdriver"
)

// pipelineStateKey identifies a pipeline state of a shader. A pipeline state is made for one
// render target format, depth format, blend, and render state, so all are part of the key.
type pipelineStateKey struct {
	blend       graphicsdriver.Blend
	renderState graphicsdriver.RenderState
	rtvFormat   _DXGI_FORMAT
	dsvFormat   _DXGI_FORMAT
}

type shader12 struct {
	graphics               *graphics12
	userConstantBufferSize uint32
	is3D                   bool

	// vertexShader is shared for 2D shaders (must not be released) and owned for 3D shaders.
	vertexShader     *_ID3DBlob
	ownsVertexShader bool
	pixelShader      *_ID3DBlob

	pipelineStates map[pipelineStateKey]*_ID3D12PipelineState
	disposed       bool
}

func (s *shader12) Dispose() {
	if s.disposed {
		return
	}
	s.disposed = true
	s.graphics.removeShader(s)
}

func (s *shader12) disposeImpl() {
	for c, p := range s.pipelineStates {
		p.Release()
		delete(s.pipelineStates, c)
	}

	if s.pixelShader != nil {
		s.pixelShader.Release()
		s.pixelShader = nil
	}
	if s.ownsVertexShader && s.vertexShader != nil {
		s.vertexShader.Release()
	}
	s.vertexShader = nil
}

func (s *shader12) pipelineState(blend graphicsdriver.Blend, renderState graphicsdriver.RenderState, rtvFormat, dsvFormat _DXGI_FORMAT) (*_ID3D12PipelineState, error) {
	if dsvFormat == _DXGI_FORMAT_UNKNOWN {
		renderState.DepthTest = graphicsdriver.DepthNone
		renderState.DepthWrite = false
	}
	key := pipelineStateKey{
		blend:       blend,
		renderState: renderState,
		rtvFormat:   rtvFormat,
		dsvFormat:   dsvFormat,
	}
	if state, ok := s.pipelineStates[key]; ok {
		return state, nil
	}

	state, err := s.graphics.pipelineStates.newPipelineState(s.graphics.device, s.vertexShader, s.pixelShader, blend, renderState, rtvFormat, dsvFormat, s.is3D)
	if err != nil {
		return nil, err
	}
	if s.pipelineStates == nil {
		s.pipelineStates = map[pipelineStateKey]*_ID3D12PipelineState{}
	}
	s.pipelineStates[key] = state
	return state, nil
}
