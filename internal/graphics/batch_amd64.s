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

#include "textflag.h"

// These functions use only SSE2, which every amd64 CPU has (GOAMD64=v1).

// A vertex is 12 floats, which are three vectors: a position (dst x, dst y, src x, src y), a color,
// and custom values.

// func convertVerticesSIMD(dst, src *float32, n int, offset *[4]float32, flags ConvertVerticesFlags)
TEXT ·convertVerticesSIMD(SB), NOSPLIT, $0-40
	MOVQ	dst+0(FP), DI
	MOVQ	src+8(FP), SI
	MOVQ	n+16(FP), CX
	MOVQ	offset+24(FP), AX
	MOVQ	flags+32(FP), BX
	MOVUPS	(AX), X7
	MOVQ	CX, R8
	ANDQ	$~1, R8

	TESTQ	$2, BX
	JNZ	copy_custom

	TESTQ	$1, BX
	JNZ	premul_nocopy

	// Case 0: !PremultiplyAlpha, !CopyCustom.
	TESTQ	R8, R8
	JZ	case0_tail
case0_loop2:
	MOVUPS	0(SI), X0
	MOVUPS	16(SI), X1
	MOVUPS	48(SI), X2
	MOVUPS	64(SI), X3
	ADDPS	X7, X0
	ADDPS	X7, X2
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
	MOVUPS	X2, 48(DI)
	MOVUPS	X3, 64(DI)
	ADDQ	$96, SI
	ADDQ	$96, DI
	SUBQ	$2, R8
	JNZ	case0_loop2
case0_tail:
	TESTQ	$1, CX
	JZ	case0_done
	MOVUPS	0(SI), X0
	MOVUPS	16(SI), X1
	ADDPS	X7, X0
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
case0_done:
	RET

premul_nocopy:
	// Case 1: PremultiplyAlpha, !CopyCustom.
	// X6 is (1, 1, 1, 1).
	MOVL	$0x3f800000, DX
	MOVD	DX, X6
	SHUFPS	$0x00, X6, X6
	TESTQ	R8, R8
	JZ	case1_tail
case1_loop2:
	MOVUPS	0(SI), X0
	MOVUPS	16(SI), X1
	MOVUPS	48(SI), X2
	MOVUPS	64(SI), X3
	ADDPS	X7, X0
	ADDPS	X7, X2
	// Multiply (r, g, b, a) by (a, a, a, 1).
	MOVAPS	X1, X4
	MOVAPS	X3, X5
	SHUFPS	$0x0f, X6, X4 // (a0, a0, 1, 1)
	SHUFPS	$0x0f, X6, X5 // (a1, a1, 1, 1)
	SHUFPS	$0x80, X4, X4 // (a0, a0, a0, 1)
	SHUFPS	$0x80, X5, X5 // (a1, a1, a1, 1)
	MULPS	X4, X1
	MULPS	X5, X3
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
	MOVUPS	X2, 48(DI)
	MOVUPS	X3, 64(DI)
	ADDQ	$96, SI
	ADDQ	$96, DI
	SUBQ	$2, R8
	JNZ	case1_loop2
case1_tail:
	TESTQ	$1, CX
	JZ	case1_done
	MOVUPS	0(SI), X0
	MOVUPS	16(SI), X1
	ADDPS	X7, X0
	MOVAPS	X1, X4
	SHUFPS	$0x0f, X6, X4
	SHUFPS	$0x80, X4, X4
	MULPS	X4, X1
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
case1_done:
	RET

copy_custom:
	TESTQ	$1, BX
	JNZ	premul_copy

	// Case 2: !PremultiplyAlpha, CopyCustom.
	TESTQ	R8, R8
	JZ	case2_tail
case2_loop2:
	MOVUPS	0(SI), X0
	MOVUPS	16(SI), X1
	MOVUPS	32(SI), X2
	MOVUPS	48(SI), X3
	MOVUPS	64(SI), X4
	MOVUPS	80(SI), X5
	ADDPS	X7, X0
	ADDPS	X7, X3
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
	MOVUPS	X2, 32(DI)
	MOVUPS	X3, 48(DI)
	MOVUPS	X4, 64(DI)
	MOVUPS	X5, 80(DI)
	ADDQ	$96, SI
	ADDQ	$96, DI
	SUBQ	$2, R8
	JNZ	case2_loop2
case2_tail:
	TESTQ	$1, CX
	JZ	case2_done
	MOVUPS	0(SI), X0
	MOVUPS	16(SI), X1
	MOVUPS	32(SI), X2
	ADDPS	X7, X0
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
	MOVUPS	X2, 32(DI)
case2_done:
	RET

premul_copy:
	// Case 3: PremultiplyAlpha, CopyCustom.
	// X6 is (1, 1, 1, 1).
	MOVL	$0x3f800000, DX
	MOVD	DX, X6
	SHUFPS	$0x00, X6, X6
	TESTQ	R8, R8
	JZ	case3_tail
case3_loop2:
	MOVUPS	0(SI), X0
	MOVUPS	16(SI), X1
	MOVUPS	32(SI), X2
	MOVUPS	48(SI), X3
	MOVUPS	64(SI), X4
	MOVUPS	80(SI), X5
	ADDPS	X7, X0
	ADDPS	X7, X3
	MOVAPS	X1, X8
	MOVAPS	X4, X9
	SHUFPS	$0x0f, X6, X8 // (a0, a0, 1, 1)
	SHUFPS	$0x0f, X6, X9 // (a1, a1, 1, 1)
	SHUFPS	$0x80, X8, X8 // (a0, a0, a0, 1)
	SHUFPS	$0x80, X9, X9 // (a1, a1, a1, 1)
	MULPS	X8, X1
	MULPS	X9, X4
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
	MOVUPS	X2, 32(DI)
	MOVUPS	X3, 48(DI)
	MOVUPS	X4, 64(DI)
	MOVUPS	X5, 80(DI)
	ADDQ	$96, SI
	ADDQ	$96, DI
	SUBQ	$2, R8
	JNZ	case3_loop2
case3_tail:
	TESTQ	$1, CX
	JZ	case3_done
	MOVUPS	0(SI), X0
	MOVUPS	16(SI), X1
	MOVUPS	32(SI), X2
	ADDPS	X7, X0
	MOVAPS	X1, X8
	SHUFPS	$0x0f, X6, X8
	SHUFPS	$0x80, X8, X8
	MULPS	X8, X1
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
	MOVUPS	X2, 32(DI)
case3_done:
	RET

// func translateVerticesSIMD(vertices *float32, n int, offset *[4]float32)
TEXT ·translateVerticesSIMD(SB), NOSPLIT, $0-24
	MOVQ	vertices+0(FP), DI
	MOVQ	n+8(FP), CX
	MOVQ	offset+16(FP), AX
	MOVUPS	(AX), X7
	MOVQ	CX, DX
	ANDQ	$~3, DX
	JZ	tail

loop4:
	MOVUPS	0(DI), X0
	MOVUPS	48(DI), X1
	MOVUPS	96(DI), X2
	MOVUPS	144(DI), X3
	ADDPS	X7, X0
	ADDPS	X7, X1
	ADDPS	X7, X2
	ADDPS	X7, X3
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 48(DI)
	MOVUPS	X2, 96(DI)
	MOVUPS	X3, 144(DI)
	ADDQ	$192, DI
	SUBQ	$4, DX
	JNZ	loop4

tail:
	ANDQ	$3, CX
	JZ	done

loop1:
	MOVUPS	(DI), X0
	ADDPS	X7, X0
	MOVUPS	X0, (DI)
	ADDQ	$48, DI
	DECQ	CX
	JNZ	loop1

done:
	RET

// func translateQuadInstancesSIMD(quads *QuadInstance, n int, offset *[8]float32)
TEXT ·translateQuadInstancesSIMD(SB), NOSPLIT, $0-24
	MOVQ	quads+0(FP), DI
	MOVQ	n+8(FP), CX
	MOVQ	offset+16(FP), AX
	MOVUPS	0(AX), X6
	MOVUPS	16(AX), X7
	MOVQ	CX, DX
	ANDQ	$~1, DX
	JZ	tail

loop2:
	MOVUPS	0(DI), X0
	MOVUPS	16(DI), X1
	MOVUPS	48(DI), X2
	MOVUPS	64(DI), X3
	ADDPS	X6, X0
	ADDPS	X7, X1
	ADDPS	X6, X2
	ADDPS	X7, X3
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)
	MOVUPS	X2, 48(DI)
	MOVUPS	X3, 64(DI)
	ADDQ	$96, DI
	SUBQ	$2, DX
	JNZ	loop2

tail:
	TESTQ	$1, CX
	JZ	done
	MOVUPS	0(DI), X0
	MOVUPS	16(DI), X1
	ADDPS	X6, X0
	ADDPS	X7, X1
	MOVUPS	X0, 0(DI)
	MOVUPS	X1, 16(DI)

done:
	RET

// func widenIndicesSIMD(dst *uint32, src *uint16, n int)
TEXT ·widenIndicesSIMD(SB), NOSPLIT, $0-24
	MOVQ	dst+0(FP), DI
	MOVQ	src+8(FP), SI
	MOVQ	n+16(FP), CX
	PXOR	X7, X7
	// DX is the number of the elements processed eight at a time.
	MOVQ	CX, DX
	ANDQ	$~7, DX
	JZ	tail

loop8:
	MOVOU	(SI), X0
	MOVOA	X0, X1
	PUNPCKLWL	X7, X0
	PUNPCKHWL	X7, X1
	MOVOU	X0, (DI)
	MOVOU	X1, 16(DI)
	ADDQ	$16, SI
	ADDQ	$32, DI
	SUBQ	$8, DX
	JNZ	loop8

tail:
	ANDQ	$7, CX
	JZ	done

loop1:
	MOVWLZX	(SI), AX
	MOVL	AX, (DI)
	ADDQ	$2, SI
	ADDQ	$4, DI
	DECQ	CX
	JNZ	loop1

done:
	RET

// func offsetIndicesSIMD(indices *uint32, n int, offset uint32)
TEXT ·offsetIndicesSIMD(SB), NOSPLIT, $0-20
	MOVQ	indices+0(FP), DI
	MOVQ	n+8(FP), CX
	MOVL	offset+16(FP), AX
	MOVD	AX, X7
	PSHUFD	$0x00, X7, X7
	MOVQ	CX, DX
	ANDQ	$~7, DX
	JZ	tail

loop8:
	MOVOU	(DI), X0
	MOVOU	16(DI), X1
	PADDL	X7, X0
	PADDL	X7, X1
	MOVOU	X0, (DI)
	MOVOU	X1, 16(DI)
	ADDQ	$32, DI
	SUBQ	$8, DX
	JNZ	loop8

tail:
	ANDQ	$7, CX
	JZ	done

loop1:
	ADDL	AX, (DI)
	ADDQ	$4, DI
	DECQ	CX
	JNZ	loop1

done:
	RET

// UMAXL sets acc to the unsigned maximum of acc and src, both of which are biased by 1<<31 so that
// a signed comparison works as an unsigned one: SSE2 has no unsigned comparison of 32-bit integers.
#define UMAXL(src, acc, tmp) \
	MOVOA	acc, tmp \
	PCMPGTL	src, tmp \
	PAND	tmp, acc \
	PANDN	src, tmp \
	POR	tmp, acc

// func maxIndexSIMD(indices *uint32, n int) uint32
TEXT ·maxIndexSIMD(SB), NOSPLIT, $0-20
	MOVQ	indices+0(FP), SI
	MOVQ	n+8(FP), CX
	// X6 is the bias. The accumulators X0 and X1 start at the biased 0.
	MOVL	$0x80000000, AX
	MOVD	AX, X6
	PSHUFD	$0x00, X6, X6
	MOVOA	X6, X0
	MOVOA	X6, X1
	MOVQ	CX, DX
	ANDQ	$~7, DX
	JZ	reduce

loop8:
	MOVOU	(SI), X2
	MOVOU	16(SI), X3
	PXOR	X6, X2
	PXOR	X6, X3
	UMAXL(X2, X0, X4)
	UMAXL(X3, X1, X5)
	ADDQ	$32, SI
	SUBQ	$8, DX
	JNZ	loop8

reduce:
	UMAXL(X1, X0, X4)
	PSHUFD	$0x4e, X0, X1
	UMAXL(X1, X0, X4)
	PSHUFD	$0xb1, X0, X1
	UMAXL(X1, X0, X4)
	MOVD	X0, AX
	XORL	$0x80000000, AX
	ANDQ	$7, CX
	JZ	done

loop1:
	MOVL	(SI), DX
	CMPL	DX, AX
	CMOVLHI	DX, AX
	ADDQ	$4, SI
	DECQ	CX
	JNZ	loop1

done:
	MOVL	AX, ret+16(FP)
	RET
