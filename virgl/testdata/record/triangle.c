/*
 * Copyright 2026 The ggfx Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// The guest compiles this file with gcc. Without the next line, go vet refuses the folder when cgo is on.
//go:build ignore

/*
 * Draw one triangle on a 64 x 64 texture with EGL surfaceless and OpenGL ES 2.
 * Usage: triangle [clear|scene|texture|arith|integer|kill|branch|loop|deriv|configs|stencil|depth|dsclear|
 * dsafields|stencilref|stencilref2|depthtex|offset|offset2|copysub|copyimg|copyrgb|copypb|mipmap|vformats|
 * constattr|ushort2|instanced|lines|pointcoord].
 * The argument clear skips the triangle. The argument scene draws the scene of draw_scene and prints its pixels. The argument
 * texture draws the scene of draw_textures and prints every fourth pixel. The arguments arith, integer,
 * kill, branch, loop, and deriv draw the scenes of draw_arith, draw_integer, draw_kill, draw_branch,
 * draw_loop, and draw_deriv, and print every fourth pixel. The kill scene also prints the pixels at the
 * edges of its discard. The kill and deriv scenes draw a second time into a pbuffer surface.
 * The arguments stencil, depth, dsclear, dsafields, stencilref, stencilref2, depthtex, offset, and
 * offset2 draw the depth and stencil scenes of ds_scenes and print every fourth pixel. Each scene except
 * stencilref2 and offset2 draws a second time into a pbuffer surface with depth 24 and stencil 8. The
 * argument configs prints the EGL configs, the config that eglChooseConfig gives for RGBA 8 and stencil
 * 8, the names of GL_EXTENSIONS, and the limits that Mesa reports. It draws nothing.
 * The arguments copysub, copyimg, copyrgb, and copypb copy a box of a painted source into a texture, as
 * copy_scenes gives. They draw the texture on the target and print every fourth pixel. The copyrgb scene also prints the pixels of its RGB texture.
 * The argument mipmap calls glGenerateMipmap on a painted texture and draws its level 2.
 * The arguments vformats, constattr, ushort2, and instanced draw the vertex scenes of vertex_scenes and print every
 * fourth pixel. Their vertex attributes have the forms that change the vertex elements of Mesa.
 * The argument lines draws points, lines, line strips, a line loop, a triangle strip, and a triangle fan,
 * and prints every fourth pixel. The argument pointcoord draws points whose color is gl_PointCoord.
 * Without an argument, the program prints the renderer, the version, and five pixels.
 * It exits with 1 on an EGL error, a GL error, or a shader error.
 */

#include <EGL/egl.h>
#include <EGL/eglext.h>
#include <GLES2/gl2.h>
#include <GLES2/gl2ext.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static const char vertex_src[] =
	"attribute vec2 a;\n"
	"attribute vec3 b;\n"
	"varying vec3 v;\n"
	"void main() {\n"
	"  v = b;\n"
	"  gl_Position = vec4(a, 0.0, 1.0);\n"
	"}\n";

static const char fragment_src[] =
	"precision mediump float;\n"
	"varying vec3 v;\n"
	"void main() {\n"
	"  gl_FragColor = vec4(v, 1.0);\n"
	"}\n";

/* Corners in this order: red at the lower left, green at the lower right, blue at the top. */
static const float triangle[] = {
	-0.8f, -0.8f, 1.0f, 0.0f, 0.0f,
	 0.8f, -0.8f, 0.0f, 1.0f, 0.0f,
	 0.0f,  0.8f, 0.0f, 0.0f, 1.0f,
};

static void egl_fail(const char *what) {
	fprintf(stderr, "%s: EGL error 0x%x\n", what, eglGetError());
	exit(1);
}

static void gl_check(const char *what) {
	GLenum e = glGetError();
	if (e != GL_NO_ERROR) {
		fprintf(stderr, "%s: GL error 0x%x\n", what, e);
		exit(1);
	}
}

static GLuint compile(GLenum type, const char *src) {
	GLuint s = glCreateShader(type);
	GLint ok = GL_FALSE;
	glShaderSource(s, 1, &src, NULL);
	glCompileShader(s);
	glGetShaderiv(s, GL_COMPILE_STATUS, &ok);
	if (!ok) {
		char log[1024];
		glGetShaderInfoLog(s, sizeof log, NULL, log);
		fprintf(stderr, "shader: %s\n", log);
		exit(1);
	}
	return s;
}

static void draw_triangle(void) {
	GLuint prog = glCreateProgram();
	GLint linked = GL_FALSE;
	GLuint vs = compile(GL_VERTEX_SHADER, vertex_src);
	GLuint fs = compile(GL_FRAGMENT_SHADER, fragment_src);
	GLuint vb;

	glAttachShader(prog, vs);
	glAttachShader(prog, fs);
	glBindAttribLocation(prog, 0, "a");
	glBindAttribLocation(prog, 1, "b");
	glLinkProgram(prog);
	glGetProgramiv(prog, GL_LINK_STATUS, &linked);
	if (!linked) {
		char log[1024];
		glGetProgramInfoLog(prog, sizeof log, NULL, log);
		fprintf(stderr, "program: %s\n", log);
		exit(1);
	}
	glUseProgram(prog);

	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glBufferData(GL_ARRAY_BUFFER, sizeof triangle, triangle, GL_STATIC_DRAW);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 5 * sizeof(float), (void *)0);
	glVertexAttribPointer(1, 3, GL_FLOAT, GL_FALSE, 5 * sizeof(float), (void *)(2 * sizeof(float)));
	glEnableVertexAttribArray(0);
	glEnableVertexAttribArray(1);
	gl_check("vertex setup");

	/* The default front face is counterclockwise, and the triangle is counterclockwise. */
	glEnable(GL_CULL_FACE);
	glDrawArrays(GL_TRIANGLES, 0, 3);
	gl_check("draw");
}

static void print_pixel(int x, int y) {
	unsigned char p[4];
	glReadPixels(x, y, 1, 1, GL_RGBA, GL_UNSIGNED_BYTE, p);
	gl_check("glReadPixels");
	printf("pixel %d %d: %d %d %d %d\n", x, y, p[0], p[1], p[2], p[3]);
}

/*
 * The scene holds two quads in one index buffer. Quad A is indexes 0 to 5, and quad B is
 * indexes 6 to 11. The uniform offset moves a quad in NDC, where 1 unit is 32 pixels.
 */
static const char scene_vertex_src[] =
	"attribute vec2 a;\n"
	"uniform vec2 offset;\n"
	"void main() {\n"
	"  gl_Position = vec4(a + offset, 0.0, 1.0);\n"
	"}\n";

static const char scene_fragment_src[] =
	"precision mediump float;\n"
	"uniform vec4 color;\n"
	"void main() {\n"
	"  gl_FragColor = color;\n"
	"}\n";

/* Quad A covers pixels 0 to 32, and quad B covers pixels 32 to 64. */
static const float scene_positions[] = {
	-1.0f, -1.0f, 0.0f, -1.0f, 0.0f, 0.0f, -1.0f, 0.0f,
	 0.0f,  0.0f, 1.0f,  0.0f, 1.0f, 1.0f,  0.0f, 1.0f,
};

/* Quad B after the buffer update covers pixels 40 to 64 in x and 0 to 24 in y. */
static const float scene_moved[] = {
	0.25f, -1.0f, 1.0f, -1.0f, 1.0f, -0.25f, 0.25f, -0.25f,
};

static const unsigned short scene_indices[] = {0, 1, 2, 0, 2, 3, 4, 5, 6, 4, 6, 7};

static void draw_scene(void) {
	GLuint prog = glCreateProgram();
	GLint linked = GL_FALSE;
	GLuint vs = compile(GL_VERTEX_SHADER, scene_vertex_src);
	GLuint fs = compile(GL_FRAGMENT_SHADER, scene_fragment_src);
	GLuint vb;
	GLuint ib;
	GLint offset_loc;
	GLint color_loc;

	glAttachShader(prog, vs);
	glAttachShader(prog, fs);
	glBindAttribLocation(prog, 0, "a");
	glLinkProgram(prog);
	glGetProgramiv(prog, GL_LINK_STATUS, &linked);
	if (!linked) {
		char log[1024];
		glGetProgramInfoLog(prog, sizeof log, NULL, log);
		fprintf(stderr, "program: %s\n", log);
		exit(1);
	}
	glUseProgram(prog);
	offset_loc = glGetUniformLocation(prog, "offset");
	color_loc = glGetUniformLocation(prog, "color");

	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glBufferData(GL_ARRAY_BUFFER, sizeof scene_positions, scene_positions, GL_STATIC_DRAW);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 2 * sizeof(float), (void *)0);
	glEnableVertexAttribArray(0);

	glGenBuffers(1, &ib);
	glBindBuffer(GL_ELEMENT_ARRAY_BUFFER, ib);
	glBufferData(GL_ELEMENT_ARRAY_BUFFER, sizeof scene_indices, scene_indices, GL_STATIC_DRAW);
	gl_check("scene setup");

	/* Quad B in red, moved by (-0.5, -0.5) to pixels 16 to 48. */
	glUniform2f(offset_loc, -0.5f, -0.5f);
	glUniform4f(color_loc, 1.0f, 0.0f, 0.0f, 1.0f);
	glDrawElements(GL_TRIANGLES, 6, GL_UNSIGNED_SHORT, (void *)12);

	/* Quad A in green, moved by (0.25, 0.25) to pixels 8 to 40. */
	glUniform2f(offset_loc, 0.25f, 0.25f);
	glUniform4f(color_loc, 0.0f, 1.0f, 0.0f, 1.0f);
	glDrawElements(GL_TRIANGLES, 6, GL_UNSIGNED_SHORT, (void *)0);
	gl_check("two quads");

	/* Quad B in blue, moved to pixels 8 to 40 in x. The scissor keeps pixels 8 to 24 and 40 to 52. */
	glEnable(GL_SCISSOR_TEST);
	glScissor(8, 40, 16, 12);
	glUniform2f(offset_loc, -0.75f, 0.0f);
	glUniform4f(color_loc, 0.0f, 0.0f, 1.0f, 1.0f);
	glDrawElements(GL_TRIANGLES, 6, GL_UNSIGNED_SHORT, (void *)12);
	gl_check("scissor draw");

	/* Quad A in white with alpha 0.5, blended over part of the first quad. */
	glEnable(GL_BLEND);
	glBlendFunc(GL_SRC_ALPHA, GL_ONE_MINUS_SRC_ALPHA);
	glUniform2f(offset_loc, 0.25f, 0.5f);
	glUniform4f(color_loc, 1.0f, 1.0f, 1.0f, 0.5f);
	glDrawElements(GL_TRIANGLES, 6, GL_UNSIGNED_SHORT, (void *)0);
	gl_check("blend draw");

	/* Turn off the scissor and the blend. Then move quad B and draw it in magenta. */
	glDisable(GL_SCISSOR_TEST);
	glDisable(GL_BLEND);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glBufferSubData(GL_ARRAY_BUFFER, 4 * 2 * sizeof(float), sizeof scene_moved, scene_moved);
	glUniform2f(offset_loc, 0.0f, 0.0f);
	glUniform4f(color_loc, 1.0f, 0.0f, 1.0f, 1.0f);
	glDrawElements(GL_TRIANGLES, 6, GL_UNSIGNED_SHORT, (void *)12);
	gl_check("final draw");
}

/* Pixels of the scene. Each pair of points lies inside or outside a scissor or blend edge. */
static void print_scene_pixels(void) {
	static const int points[][2] = {
		{2, 2}, {44, 44}, {10, 10}, {20, 20}, {44, 20}, {12, 44}, {8, 45}, {7, 45},
		{20, 50}, {23, 50}, {24, 50}, {12, 52}, {12, 39}, {12, 40}, {30, 44}, {50, 10}, {50, 50},
	};
	size_t i;

	for (i = 0; i < sizeof points / sizeof points[0]; i++) {
		print_pixel(points[i][0], points[i][1]);
	}
}

/*
 * The texture scene draws cells of 16 x 16 pixels in a grid of 4 x 4 cells. Each cell samples one
 * texture with one sampler state. Cell (c, r) covers the pixels 16c to 16c+15 in x and 16r to 16r+15 in y.
 */
static const char tex_vertex_src[] =
	"attribute vec2 a;\n"
	"attribute vec2 t;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  uv = t;\n"
	"  gl_Position = vec4(a, 0.0, 1.0);\n"
	"}\n";

static const char tex_fragment_src[] =
	"precision highp float;\n"
	"uniform sampler2D s;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  gl_FragColor = texture2D(s, uv);\n"
	"}\n";

static const char bias_fragment_src[] =
	"precision highp float;\n"
	"uniform sampler2D s;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  gl_FragColor = texture2D(s, uv, 4.0);\n"
	"}\n";

static GLuint tex_program(const char *fs_src) {
	GLuint prog = glCreateProgram();
	GLint linked = GL_FALSE;
	glAttachShader(prog, compile(GL_VERTEX_SHADER, tex_vertex_src));
	glAttachShader(prog, compile(GL_FRAGMENT_SHADER, fs_src));
	glBindAttribLocation(prog, 0, "a");
	glBindAttribLocation(prog, 1, "t");
	glLinkProgram(prog);
	glGetProgramiv(prog, GL_LINK_STATUS, &linked);
	if (!linked) {
		char log[1024];
		glGetProgramInfoLog(prog, sizeof log, NULL, log);
		fprintf(stderr, "program: %s\n", log);
		exit(1);
	}
	return prog;
}

/* Draw the rectangle from (x0, y0) to (x1, y1) in NDC with the texture coordinates t0 to t1 in both directions. */
static void draw_rect(float x0, float y0, float x1, float y1, float t0, float t1) {
	float v[] = {
		x0, y0, t0, t0, x1, y0, t1, t0, x1, y1, t1, t1,
		x0, y0, t0, t0, x1, y1, t1, t1, x0, y1, t0, t1,
	};
	glBufferData(GL_ARRAY_BUFFER, sizeof v, v, GL_STREAM_DRAW);
	glDrawArrays(GL_TRIANGLES, 0, 6);
}

/* Draw cell (c, r) with the texture coordinates t0 to t1 in both directions. */
static void draw_cell(int c, int r, float t0, float t1) {
	float x0 = -1.0f + 0.5f * (float)c, y0 = -1.0f + 0.5f * (float)r;
	draw_rect(x0, y0, x0 + 0.5f, y0 + 0.5f, t0, t1);
}

/* Set the filters and the wraps of the bound 2D texture. */
static void tex_params(GLint min, GLint mag, GLint wrap_s, GLint wrap_t) {
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, min);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, mag);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_WRAP_S, wrap_s);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_WRAP_T, wrap_t);
}

/* Create a 4x4 texture of one level from texels. */
static GLuint new_texture(GLint internal, GLenum format, GLenum type, const void *texels) {
	GLuint tex;
	glGenTextures(1, &tex);
	glBindTexture(GL_TEXTURE_2D, tex);
	glPixelStorei(GL_UNPACK_ALIGNMENT, 1);
	glTexImage2D(GL_TEXTURE_2D, 0, internal, 4, 4, 0, format, type, texels);
	gl_check("glTexImage2D");
	return tex;
}

/*
 * Draw the texture scene. Row 0 samples the RGBA texture with each filter and wrap.
 * Row 1 samples the luminance, alpha, and half float textures. Row 2 uses TXB with a bias of 4.
 * Row 3 draws the filters of row 2 without the bias.
 */
static void draw_textures(void) {
	unsigned char rgba[4 * 4 * 4];
	unsigned char lum[4 * 4];
	unsigned short half[4 * 4 * 4];
	GLuint prog = tex_program(tex_fragment_src);
	GLuint bias = tex_program(bias_fragment_src);
	GLuint vb, t_rgba, t_lum, t_alpha, t_half;
	int i;

	for (i = 0; i < 16; i++) {
		rgba[4 * i + 0] = (unsigned char)(16 * i);
		rgba[4 * i + 1] = (unsigned char)(255 - 16 * i);
		rgba[4 * i + 2] = (unsigned char)(64 + 8 * i);
		rgba[4 * i + 3] = 255;
		lum[i] = (unsigned char)(10 + 15 * i);
		half[4 * i + 0] = 0x3266;                              /* 0.2 */
		half[4 * i + 1] = 0x3666;                              /* 0.4 */
		half[4 * i + 2] = (unsigned short)(0x38cd + 0x10 * i); /* 0.6 and up */
		half[4 * i + 3] = 0x3a66;                              /* 0.8 */
	}

	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 4 * sizeof(float), (void *)0);
	glVertexAttribPointer(1, 2, GL_FLOAT, GL_FALSE, 4 * sizeof(float), (void *)(2 * sizeof(float)));
	glEnableVertexAttribArray(0);
	glEnableVertexAttribArray(1);

	t_rgba = new_texture(GL_RGBA, GL_RGBA, GL_UNSIGNED_BYTE, rgba);
	t_lum = new_texture(GL_LUMINANCE, GL_LUMINANCE, GL_UNSIGNED_BYTE, lum);
	t_alpha = new_texture(GL_ALPHA, GL_ALPHA, GL_UNSIGNED_BYTE, lum);
	t_half = new_texture(GL_RGBA, GL_RGBA, GL_HALF_FLOAT_OES, half);

	glUseProgram(prog);
	glBindTexture(GL_TEXTURE_2D, t_rgba);
	tex_params(GL_NEAREST, GL_NEAREST, GL_REPEAT, GL_REPEAT);
	draw_cell(0, 0, 0.0f, 2.0f);
	tex_params(GL_LINEAR, GL_LINEAR, GL_CLAMP_TO_EDGE, GL_CLAMP_TO_EDGE);
	draw_cell(1, 0, -0.5f, 1.5f);
	tex_params(GL_NEAREST, GL_NEAREST, GL_REPEAT, GL_CLAMP_TO_EDGE);
	draw_cell(2, 0, -0.5f, 1.5f);
	tex_params(GL_NEAREST, GL_NEAREST, GL_CLAMP_TO_EDGE, GL_REPEAT);
	draw_cell(3, 0, -0.5f, 1.5f);
	gl_check("rgba cells");

	glBindTexture(GL_TEXTURE_2D, t_lum);
	tex_params(GL_NEAREST, GL_NEAREST, GL_REPEAT, GL_REPEAT);
	draw_cell(0, 1, 0.0f, 1.0f);
	glBindTexture(GL_TEXTURE_2D, t_alpha);
	tex_params(GL_NEAREST, GL_NEAREST, GL_REPEAT, GL_REPEAT);
	draw_cell(1, 1, 0.0f, 1.0f);
	glBindTexture(GL_TEXTURE_2D, t_half);
	tex_params(GL_NEAREST, GL_NEAREST, GL_REPEAT, GL_REPEAT);
	draw_cell(2, 1, 0.0f, 1.0f);
	tex_params(GL_LINEAR, GL_LINEAR, GL_CLAMP_TO_EDGE, GL_CLAMP_TO_EDGE);
	draw_cell(3, 1, -0.5f, 1.5f);
	gl_check("format cells");

	glUseProgram(bias);
	glBindTexture(GL_TEXTURE_2D, t_rgba);
	tex_params(GL_NEAREST, GL_LINEAR, GL_REPEAT, GL_REPEAT);
	draw_cell(0, 2, 0.0f, 1.0f);
	glBindTexture(GL_TEXTURE_2D, t_lum);
	tex_params(GL_NEAREST, GL_LINEAR, GL_REPEAT, GL_REPEAT);
	draw_cell(1, 2, 0.0f, 1.0f);
	glBindTexture(GL_TEXTURE_2D, t_rgba);
	tex_params(GL_LINEAR, GL_NEAREST, GL_REPEAT, GL_REPEAT);
	draw_cell(2, 2, 0.0f, 1.0f);
	gl_check("bias cells");

	glUseProgram(prog);
	tex_params(GL_NEAREST, GL_LINEAR, GL_REPEAT, GL_REPEAT);
	draw_cell(0, 3, 0.0f, 1.0f);
	tex_params(GL_LINEAR, GL_NEAREST, GL_REPEAT, GL_REPEAT);
	draw_cell(1, 3, 0.0f, 1.0f);
	gl_check("cells without bias");
}

/* Create a vertex buffer with the attributes of tex_vertex_src: a position and a coordinate. */
static void cell_buffer(void) {
	GLuint vb;
	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 4 * sizeof(float), (void *)0);
	glVertexAttribPointer(1, 2, GL_FLOAT, GL_FALSE, 4 * sizeof(float), (void *)(2 * sizeof(float)));
	glEnableVertexAttribArray(0);
	glEnableVertexAttribArray(1);
}

/*
 * The arithmetic scene uses compares in conditional expressions, sign, a division, pow, and exp2.
 * Each cell has the coordinates 0 to 1 and its own uniform k.
 */
static const char compare_fragment_src[] =
	"precision highp float;\n"
	"uniform vec4 k;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  float a = uv.x < k.x ? 1.0 : 0.2;\n"
	"  float b = uv.y >= k.y ? 0.8 : 0.0;\n"
	"  float c = floor(uv.x * 4.0) == k.z ? 0.6 : 0.4;\n"
	"  float d = floor(uv.y * 4.0) != k.w ? 1.0 : 0.2;\n"
	"  gl_FragColor = vec4(a, b, c, d);\n"
	"}\n";

static const char sign_fragment_src[] =
	"precision highp float;\n"
	"uniform vec4 k;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  vec4 s = sign(vec4(uv.x - k.x, k.y - uv.y, k.z, k.w));\n"
	"  gl_FragColor = s * 0.4 + 0.6;\n"
	"}\n";

static const char power_fragment_src[] =
	"precision highp float;\n"
	"uniform vec4 k;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  float p = pow(uv.x, k.x);\n"
	"  float e = exp2(uv.y * k.y) * 0.125;\n"
	"  float d = k.z / (uv.x + k.w);\n"
	"  gl_FragColor = vec4(p, e, d, 1.0);\n"
	"}\n";

/* Draw row r of four cells with the program prog. Row k[c] is the uniform k of cell c. */
static void draw_k_row(GLuint prog, int r, const float k[4][4]) {
	GLint loc = glGetUniformLocation(prog, "k");
	int c;
	glUseProgram(prog);
	for (c = 0; c < 4; c++) {
		glUniform4fv(loc, 1, k[c]);
		draw_cell(c, r, 0.0f, 1.0f);
	}
}

/* Draw the arithmetic scene. Row 0 holds the compares, row 1 sign, and row 2 pow, exp2, and the division. */
static void draw_arith(void) {
	static const float compare_k[4][4] = {
		{0.5f, 0.5f, 2.0f, 1.0f}, {0.25f, 0.75f, 0.0f, 3.0f}, {0.75f, 0.25f, 3.0f, 0.0f}, {1.5f, -0.5f, 5.0f, 2.0f},
	};
	static const float sign_k[4][4] = {
		{0.5f, 0.5f, 0.0f, 1.0f}, {0.25f, 0.75f, -2.0f, 0.0f}, {0.75f, 0.25f, 3.0f, -1.0f}, {2.0f, -1.0f, 0.0f, 0.0f},
	};
	static const float power_k[4][4] = {
		{2.0f, 3.0f, 0.25f, 0.25f}, {0.5f, 1.0f, 0.5f, 1.0f}, {3.0f, 2.0f, 0.125f, 0.125f}, {1.0f, 0.0f, 1.0f, 1.0f},
	};
	cell_buffer();
	draw_k_row(tex_program(compare_fragment_src), 0, compare_k);
	draw_k_row(tex_program(sign_fragment_src), 1, sign_k);
	draw_k_row(tex_program(power_fragment_src), 2, power_k);
	gl_check("arith cells");
}

/*
 * The integer scene uses int arithmetic on the uniform n, and a uniform array with an index that the
 * shader computes. Each cell has its own n.
 */
static const char int_fragment_src[] =
	"precision highp float;\n"
	"precision highp int;\n"
	"uniform int n;\n"
	"void main() {\n"
	"  int j = n + 3;\n"
	"  bool lo = j < 2;\n"
	"  bool hi = j >= 4;\n"
	"  bool mid = j < 5 && n >= -2;\n"
	"  gl_FragColor = vec4(float(j) * 0.0625, lo || hi ? 0.8 : 0.2, mid ? 1.0 : 0.4, 1.0);\n"
	"}\n";

static const char index_fragment_src[] =
	"precision highp float;\n"
	"precision highp int;\n"
	"uniform int n;\n"
	"uniform vec4 arr[6];\n"
	"void main() {\n"
	"  gl_FragColor = arr[n + 3];\n"
	"}\n";

/* Draw the cells of prog with the values of n from -3 to 2, from the first cell of row r. */
static void draw_n_cells(GLuint prog, int r) {
	GLint loc = glGetUniformLocation(prog, "n");
	int i;
	glUseProgram(prog);
	for (i = 0; i < 6; i++) {
		glUniform1i(loc, i - 3);
		draw_cell(i % 4, r + i / 4, 0.0f, 1.0f);
	}
}

/* Draw the integer scene. Rows 0 and 1 hold the int arithmetic, and rows 2 and 3 the uniform array. */
static void draw_integer(void) {
	GLuint idx = tex_program(index_fragment_src);
	float arr[6][4];
	int i;
	for (i = 0; i < 6; i++) {
		arr[i][0] = (float)(20 + 30 * i) / 255.0f;
		arr[i][1] = (float)(200 - 30 * i) / 255.0f;
		arr[i][2] = (float)(10 * i) / 255.0f;
		arr[i][3] = (float)(50 + 40 * i) / 255.0f;
	}
	cell_buffer();
	draw_n_cells(tex_program(int_fragment_src), 0);
	glUseProgram(idx);
	glUniform4fv(glGetUniformLocation(idx, "arr"), 6, &arr[0][0]);
	draw_n_cells(idx, 2);
	gl_check("integer cells");
}

/*
 * The kill scene discards the pixels with x below k.x or y at or above k.y. The other pixels show
 * gl_FragCoord. One quad covers the target.
 */
static const char kill_fragment_src[] =
	"precision highp float;\n"
	"uniform vec4 k;\n"
	"void main() {\n"
	"  if (gl_FragCoord.x < k.x || gl_FragCoord.y >= k.y) discard;\n"
	"  gl_FragColor = vec4(gl_FragCoord.x / 64.0, gl_FragCoord.y / 64.0, 0.25, 1.0);\n"
	"}\n";

/* Draw the kill scene. The value of k puts pixel 20 and row 40 at the edges of the discard. */
static void draw_kill(void) {
	GLuint prog = tex_program(kill_fragment_src);
	cell_buffer();
	glUseProgram(prog);
	glUniform4f(glGetUniformLocation(prog, "k"), 20.5f, 40.5f, 0.0f, 0.0f);
	draw_rect(-1.0f, -1.0f, 1.0f, 1.0f, 0.0f, 1.0f);
	gl_check("kill quad");
}

/*
 * The branch scene uses if and else with a uniform and with a varying condition, discard inside a
 * branch, and texture samples inside branches. Each cell has the coordinates 0 to 1 and its own k.
 */
static const char uniform_branch_fragment_src[] =
	"precision highp float;\n"
	"uniform sampler2D s;\n"
	"uniform vec4 k;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  vec4 c;\n"
	"  if (k.x > 0.5) {\n"
	"    c = texture2D(s, uv * k.y, k.z);\n"
	"  } else {\n"
	"    c = vec4(uv.x, uv.y, k.w, 1.0);\n"
	"  }\n"
	"  gl_FragColor = c;\n"
	"}\n";

static const char varying_branch_fragment_src[] =
	"precision highp float;\n"
	"uniform sampler2D s;\n"
	"uniform vec4 k;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  vec4 c;\n"
	"  if (uv.x < k.x) {\n"
	"    c = texture2D(s, uv);\n"
	"  } else {\n"
	"    if (uv.y > k.y) discard;\n"
	"    c = vec4(uv.y, k.z, uv.x, 1.0);\n"
	"  }\n"
	"  gl_FragColor = c;\n"
	"}\n";

static const char nested_branch_fragment_src[] =
	"precision highp float;\n"
	"uniform sampler2D s;\n"
	"uniform vec4 k;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  vec4 c;\n"
	"  if (uv.x < k.x) {\n"
	"    if (uv.y < k.y) {\n"
	"      c = texture2D(s, uv);\n"
	"    } else {\n"
	"      c = texture2D(s, uv.yx).bgra;\n"
	"    }\n"
	"  } else {\n"
	"    c = vec4(k.z, uv.y, uv.x, 1.0);\n"
	"  }\n"
	"  gl_FragColor = c;\n"
	"}\n";

/* Create the RGBA texture of the texture scene: texel i is red 16i, green 255 - 16i, blue 64 + 8i, alpha 255. */
static GLuint rgba_texture(void) {
	unsigned char rgba[4 * 4 * 4];
	int i;
	for (i = 0; i < 16; i++) {
		rgba[4 * i + 0] = (unsigned char)(16 * i);
		rgba[4 * i + 1] = (unsigned char)(255 - 16 * i);
		rgba[4 * i + 2] = (unsigned char)(64 + 8 * i);
		rgba[4 * i + 3] = 255;
	}
	return new_texture(GL_RGBA, GL_RGBA, GL_UNSIGNED_BYTE, rgba);
}

/* Draw cell (c, r) with prog, the uniform k, and the filters of the bound texture. */
static void draw_k_cell(GLuint prog, int c, int r, const float k[4], GLint min, GLint mag) {
	glUseProgram(prog);
	glUniform4fv(glGetUniformLocation(prog, "k"), 1, k);
	tex_params(min, mag, GL_REPEAT, GL_REPEAT);
	draw_cell(c, r, 0.0f, 1.0f);
}

/*
 * Draw the branch scene. Row 0 has a uniform condition, and cell (1, 0) needs the level of detail of
 * the sample inside the branch. Row 1 has a varying condition and a discard. Row 2 nests two branches.
 */
static void draw_branch(void) {
	static const float uniform_k[4][4] = {
		{1.0f, 1.0f, 0.0f, 0.0f}, {1.0f, 1.0f, 4.0f, 0.0f}, {0.0f, 1.0f, 0.0f, 0.25f}, {1.0f, 2.0f, 0.0f, 0.0f},
	};
	static const float varying_k[4][4] = {
		{0.5f, 0.75f, 0.25f, 0.0f}, {0.25f, 0.5f, 0.75f, 0.0f}, {1.5f, 0.5f, 0.5f, 0.0f}, {-1.0f, 2.0f, 0.25f, 0.0f},
	};
	static const float nested_k[2][4] = {{0.5f, 0.5f, 0.25f, 0.0f}, {0.75f, 0.25f, 0.75f, 0.0f}};
	GLuint uniform_prog = tex_program(uniform_branch_fragment_src);
	GLuint varying_prog = tex_program(varying_branch_fragment_src);
	GLuint nested_prog = tex_program(nested_branch_fragment_src);
	int c;

	cell_buffer();
	rgba_texture();
	draw_k_cell(uniform_prog, 0, 0, uniform_k[0], GL_NEAREST, GL_NEAREST);
	draw_k_cell(uniform_prog, 1, 0, uniform_k[1], GL_LINEAR, GL_NEAREST);
	draw_k_cell(uniform_prog, 2, 0, uniform_k[2], GL_NEAREST, GL_NEAREST);
	draw_k_cell(uniform_prog, 3, 0, uniform_k[3], GL_NEAREST, GL_NEAREST);
	for (c = 0; c < 4; c++) {
		draw_k_cell(varying_prog, c, 1, varying_k[c], GL_NEAREST, GL_NEAREST);
	}
	for (c = 0; c < 2; c++) {
		draw_k_cell(nested_prog, c, 2, nested_k[c], GL_NEAREST, GL_NEAREST);
	}
	gl_check("branch cells");
}

/*
 * The loop scene uses loops with break. The first program nests two loops with uniform bounds. The
 * second program has a bound that depends on uv and samples a texture inside the loop. The third
 * program discards inside a loop.
 */
static const char uniform_loop_fragment_src[] =
	"precision highp float;\n"
	"precision highp int;\n"
	"uniform int n;\n"
	"uniform int m;\n"
	"uniform vec4 k;\n"
	"void main() {\n"
	"  vec4 acc = vec4(0.0);\n"
	"  for (int i = 0; i < 64; i++) {\n"
	"    if (i >= n) break;\n"
	"    for (int j = 0; j < 64; j++) {\n"
	"      if (j >= m) break;\n"
	"      acc += k;\n"
	"    }\n"
	"  }\n"
	"  gl_FragColor = acc;\n"
	"}\n";

static const char varying_loop_fragment_src[] =
	"precision highp float;\n"
	"uniform sampler2D s;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  vec4 acc = vec4(0.0);\n"
	"  float x = 0.0;\n"
	"  for (int i = 0; i < 64; i++) {\n"
	"    if (x > uv.x) break;\n"
	"    acc += texture2D(s, vec2(x + 0.125, uv.y)) * 0.2;\n"
	"    x += 0.25;\n"
	"  }\n"
	"  gl_FragColor = acc;\n"
	"}\n";

static const char discard_loop_fragment_src[] =
	"precision highp float;\n"
	"precision highp int;\n"
	"uniform int n;\n"
	"uniform vec4 k;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  float a = 0.0;\n"
	"  for (int i = 0; i < 64; i++) {\n"
	"    if (i >= n) break;\n"
	"    a += 0.0625;\n"
	"    if (uv.x < a * k.x) discard;\n"
	"  }\n"
	"  gl_FragColor = vec4(a, uv.x, uv.y, 1.0);\n"
	"}\n";

/*
 * Draw the loop scene. Row 0 runs n * m iterations of the nested loops, and the bound 64 limits the
 * last cell. Row 1 samples the RGBA texture inside the loop. Row 2 discards inside the loop.
 */
static void draw_loop(void) {
	static const int counts[4][2] = {{0, 5}, {1, 1}, {3, 2}, {100, 3}};
	static const float loop_k[4] = {0.0078125f, 0.01171875f, 0.00390625f, 0.03125f};
	static const float discard_k[4] = {2.0f, 0.0f, 0.0f, 0.0f};
	GLuint uniform_prog = tex_program(uniform_loop_fragment_src);
	GLuint varying_prog = tex_program(varying_loop_fragment_src);
	GLuint discard_prog = tex_program(discard_loop_fragment_src);
	int c;

	cell_buffer();
	glUseProgram(uniform_prog);
	glUniform4fv(glGetUniformLocation(uniform_prog, "k"), 1, loop_k);
	for (c = 0; c < 4; c++) {
		glUniform1i(glGetUniformLocation(uniform_prog, "n"), counts[c][0]);
		glUniform1i(glGetUniformLocation(uniform_prog, "m"), counts[c][1]);
		draw_cell(c, 0, 0.0f, 1.0f);
	}
	rgba_texture();
	tex_params(GL_NEAREST, GL_NEAREST, GL_REPEAT, GL_REPEAT);
	glUseProgram(varying_prog);
	draw_cell(0, 1, 0.0f, 1.0f);
	draw_cell(1, 1, -0.5f, 1.5f);
	glUseProgram(discard_prog);
	glUniform4fv(glGetUniformLocation(discard_prog, "k"), 1, discard_k);
	for (c = 0; c < 2; c++) {
		glUniform1i(glGetUniformLocation(discard_prog, "n"), 2 + 3 * c);
		draw_cell(c, 2, 0.0f, 1.0f);
	}
	gl_check("loop cells");
}

/*
 * The derivative scene draws dFdx and dFdy of two linear functions of uv. The derivatives of q are
 * inside a branch with a uniform condition. The texture sample keeps the branch, and its alpha is 1,
 * so q equals p.y. The left half takes the branch, and the right half does not. The alpha of the
 * color stays 1, because the pbuffer has no alpha channel.
 */
static const char deriv_fragment_src[] =
	"#extension GL_OES_standard_derivatives : enable\n"
	"precision highp float;\n"
	"uniform sampler2D s;\n"
	"uniform vec4 k;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  vec2 p = vec2(uv.x + 2.0 * uv.y, 3.0 * uv.x - uv.y);\n"
	"  vec4 c = vec4(0.5 + dFdx(p.x) * k.x, 0.5 + dFdy(p.x) * k.x, 0.25, 1.0);\n"
	"  if (k.y > 0.5) {\n"
	"    vec4 t = texture2D(s, uv);\n"
	"    float q = p.y * t.a;\n"
	"    c.z = 0.5 + (dFdx(q) * 0.5 + dFdy(q)) * k.x;\n"
	"  }\n"
	"  gl_FragColor = c;\n"
	"}\n";

/* Draw the derivative scene: each half of the target has uv from 0 to 1. */
static void draw_deriv(void) {
	GLuint prog = tex_program(deriv_fragment_src);
	GLint loc = glGetUniformLocation(prog, "k");
	cell_buffer();
	rgba_texture();
	tex_params(GL_NEAREST, GL_NEAREST, GL_REPEAT, GL_REPEAT);
	glUseProgram(prog);
	glUniform4f(loc, 2.0f, 1.0f, 0.0f, 0.0f);
	draw_rect(-1.0f, -1.0f, 0.0f, 1.0f, 0.0f, 1.0f);
	glUniform4f(loc, 2.0f, 0.0f, 0.0f, 0.0f);
	draw_rect(0.0f, -1.0f, 1.0f, 1.0f, 0.0f, 1.0f);
	gl_check("deriv quads");
}

/*
 * The depth and stencil scenes draw quads of one color at one depth. The uniform z is the z of the quad
 * in NDC, so the window depth is 0.5 + 0.5 * z with the default depth range. A quad covers whole pixels:
 * ds_quad takes pixel coordinates, and 32 pixels are 1 unit of NDC.
 */
static const char ds_vertex_src[] =
	"attribute vec2 a;\n"
	"uniform float z;\n"
	"void main() {\n"
	"  gl_Position = vec4(a, z, 1.0);\n"
	"}\n";

static const char ds_fragment_src[] =
	"precision mediump float;\n"
	"uniform vec4 color;\n"
	"void main() {\n"
	"  gl_FragColor = color;\n"
	"}\n";

/* The program of the depth and stencil scenes and its uniforms. on_pbuffer is 1 while a scene draws into the pbuffer. */
static GLuint ds_prog;
static GLint ds_z, ds_color;
static int on_pbuffer;

/* Make the program and the vertex buffer of the depth and stencil scenes, and set the default state. */
static void ds_setup(void) {
	GLint linked = GL_FALSE;
	ds_prog = glCreateProgram();
	glAttachShader(ds_prog, compile(GL_VERTEX_SHADER, ds_vertex_src));
	glAttachShader(ds_prog, compile(GL_FRAGMENT_SHADER, ds_fragment_src));
	glBindAttribLocation(ds_prog, 0, "a");
	glLinkProgram(ds_prog);
	glGetProgramiv(ds_prog, GL_LINK_STATUS, &linked);
	if (!linked) {
		fprintf(stderr, "program: depth and stencil\n");
		exit(1);
	}
	ds_z = glGetUniformLocation(ds_prog, "z");
	ds_color = glGetUniformLocation(ds_prog, "color");
	cell_buffer();
	glUseProgram(ds_prog);
	glDisable(GL_DEPTH_TEST);
	glDisable(GL_STENCIL_TEST);
	glDisable(GL_BLEND);
	glDepthMask(GL_TRUE);
	glStencilMask(0xff);
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	glDepthRangef(0.0f, 1.0f);
	gl_check("depth and stencil setup");
}

/*
 * Draw the pixels x0 to x1-1 and y0 to y1-1 at the NDC z in the color (r, g, b, 1). The quad is front
 * facing (counterclockwise) unless back is 1.
 */
static void ds_quad(int x0, int y0, int x1, int y1, float z, float r, float g, float b, int back) {
	float fx0 = (float)x0 / 32.0f - 1.0f, fy0 = (float)y0 / 32.0f - 1.0f;
	float fx1 = (float)x1 / 32.0f - 1.0f, fy1 = (float)y1 / 32.0f - 1.0f;
	glUniform1f(ds_z, z);
	glUniform4f(ds_color, r, g, b, 1.0f);
	if (back) {
		draw_rect(fx1, fy0, fx0, fy1, 0.0f, 0.0f);
	} else {
		draw_rect(fx0, fy0, fx1, fy1, 0.0f, 0.0f);
	}
}

/*
 * Attach a new 64 x 64 renderbuffer of the internal format to the bound framebuffer object, at the depth
 * point, at the stencil point, or at both. The pbuffer has the depth and stencil buffer of its config, so
 * the function does nothing on the pbuffer.
 */
static void attach_depth(GLenum internal, int depth_point, int stencil_point) {
	GLuint rb;
	if (on_pbuffer) {
		return;
	}
	glGenRenderbuffers(1, &rb);
	glBindRenderbuffer(GL_RENDERBUFFER, rb);
	glRenderbufferStorage(GL_RENDERBUFFER, internal, 64, 64);
	if (depth_point) {
		glFramebufferRenderbuffer(GL_FRAMEBUFFER, GL_DEPTH_ATTACHMENT, GL_RENDERBUFFER, rb);
	}
	if (stencil_point) {
		glFramebufferRenderbuffer(GL_FRAMEBUFFER, GL_STENCIL_ATTACHMENT, GL_RENDERBUFFER, rb);
	}
	gl_check("depth renderbuffer");
	if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
		fprintf(stderr, "framebuffer with renderbuffer 0x%x is not complete\n", internal);
		exit(1);
	}
}

/* Set the stencil function and the three operations of both faces. */
static void stencil_state(GLenum func, GLint ref, GLuint mask, GLenum fail, GLenum zfail, GLenum zpass) {
	glStencilFunc(func, ref, mask);
	glStencilOp(fail, zfail, zpass);
}

/* Disable the tests and restore the masks after a depth or stencil scene. */
static void ds_finish(void) {
	glDisable(GL_DEPTH_TEST);
	glDisable(GL_STENCIL_TEST);
	glDisable(GL_BLEND);
	glDepthMask(GL_TRUE);
	glStencilMask(0xff);
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	glDepthRangef(0.0f, 1.0f);
	gl_check("depth and stencil scene");
}

/*
 * The stencil scene clips in the style of HWUI. It writes clip 1 into the stencil with the color writes
 * off, then clip 2 inside clip 1 with INCR. Then it draws a red quad where the stencil is 1 and a green
 * quad where it is 2. The framebuffer object has a STENCIL_INDEX8 renderbuffer.
 */
static void draw_stencil(void) {
	ds_setup();
	attach_depth(GL_STENCIL_INDEX8, 0, 1);
	glClearStencil(0);
	glClear(GL_STENCIL_BUFFER_BIT);
	glEnable(GL_STENCIL_TEST);
	glColorMask(GL_FALSE, GL_FALSE, GL_FALSE, GL_FALSE);
	stencil_state(GL_ALWAYS, 1, 0xff, GL_KEEP, GL_KEEP, GL_REPLACE);
	ds_quad(8, 8, 40, 40, 0.0f, 1.0f, 1.0f, 1.0f, 0);
	stencil_state(GL_EQUAL, 1, 0xff, GL_KEEP, GL_KEEP, GL_INCR);
	ds_quad(24, 24, 56, 56, 0.0f, 1.0f, 1.0f, 1.0f, 0);
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	stencil_state(GL_EQUAL, 1, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(0, 0, 64, 64, 0.0f, 1.0f, 0.0f, 0.0f, 0);
	stencil_state(GL_EQUAL, 2, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(0, 0, 64, 64, 0.0f, 0.0f, 1.0f, 0.0f, 0);
	ds_finish();
}

/*
 * The depth scene draws three overlapping quads with LESS and the depth write on: red at depth 0.5, green
 * at 0.25, and blue at 0.75. A yellow quad at 0.5 follows with GEQUAL and the depth write off, and a
 * magenta quad at 0.4 on the right half with LESS shows that the yellow quad wrote no depth. A cyan quad
 * on the left half has the depth range 0 to 0.5 and the NDC z 0.6, so its depth is 0.4. The framebuffer
 * object has a DEPTH_COMPONENT16 renderbuffer.
 */
static void draw_depth(void) {
	ds_setup();
	attach_depth(GL_DEPTH_COMPONENT16, 1, 0);
	glClearDepthf(1.0f);
	glClear(GL_DEPTH_BUFFER_BIT);
	glEnable(GL_DEPTH_TEST);
	glDepthFunc(GL_LESS);
	ds_quad(0, 0, 40, 40, 0.0f, 1.0f, 0.0f, 0.0f, 0);
	ds_quad(24, 24, 64, 64, -0.5f, 0.0f, 1.0f, 0.0f, 0);
	ds_quad(16, 16, 48, 48, 0.5f, 0.0f, 0.0f, 1.0f, 0);
	glDepthFunc(GL_GEQUAL);
	glDepthMask(GL_FALSE);
	ds_quad(0, 0, 64, 64, 0.0f, 1.0f, 1.0f, 0.0f, 0);
	glDepthFunc(GL_LESS);
	glDepthMask(GL_TRUE);
	ds_quad(32, 0, 64, 64, -0.2f, 1.0f, 0.0f, 1.0f, 0);
	glDepthRangef(0.0f, 0.5f);
	ds_quad(0, 0, 32, 64, 0.6f, 0.0f, 1.0f, 1.0f, 0);
	ds_finish();
}

/*
 * The clear scene clears the depth to 0.25 and the stencil to 0x5a. The lower half has four columns of
 * 16 pixels that test both values: LESS at 0.2 with EQUAL 0x5a, LESS at 0.3, EQUAL 0x5b, and GREATER at
 * 0.3. Then it clears the stencil alone to 0x33 and the depth alone to 0.75. The upper half tests these
 * values in the same way: LESS at 0.6 with EQUAL 0x33, LESS at 0.8, EQUAL 0x5a, and GREATER at 0.8.
 */
static void draw_dsclear(void) {
	ds_setup();
	attach_depth(0x88F0 /* GL_DEPTH24_STENCIL8_OES */, 1, 1);
	glClearDepthf(0.25f);
	glClearStencil(0x5a);
	glClear(GL_COLOR_BUFFER_BIT | GL_DEPTH_BUFFER_BIT | GL_STENCIL_BUFFER_BIT);
	glEnable(GL_DEPTH_TEST);
	glEnable(GL_STENCIL_TEST);
	glDepthFunc(GL_LESS);
	stencil_state(GL_EQUAL, 0x5a, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(0, 0, 16, 32, -0.6f, 1.0f, 0.0f, 0.0f, 0);
	ds_quad(16, 0, 32, 32, -0.4f, 1.0f, 0.0f, 0.0f, 0);
	stencil_state(GL_EQUAL, 0x5b, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(32, 0, 48, 32, -0.6f, 1.0f, 0.0f, 0.0f, 0);
	glDepthFunc(GL_GREATER);
	stencil_state(GL_EQUAL, 0x5a, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(48, 0, 64, 32, -0.4f, 0.0f, 1.0f, 0.0f, 0);
	glClearStencil(0x33);
	glClear(GL_STENCIL_BUFFER_BIT);
	glClearDepthf(0.75f);
	glClear(GL_DEPTH_BUFFER_BIT);
	glDepthFunc(GL_LESS);
	stencil_state(GL_EQUAL, 0x33, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(0, 32, 16, 64, 0.2f, 0.0f, 0.0f, 1.0f, 0);
	ds_quad(16, 32, 32, 64, 0.6f, 0.0f, 0.0f, 1.0f, 0);
	stencil_state(GL_EQUAL, 0x5a, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(32, 32, 48, 64, 0.2f, 0.0f, 0.0f, 1.0f, 0);
	glDepthFunc(GL_GREATER);
	stencil_state(GL_EQUAL, 0x33, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(48, 32, 64, 64, 0.6f, 1.0f, 1.0f, 1.0f, 0);
	ds_finish();
}

/*
 * gl_funcs holds the GL functions in the order of their GL numbers, 0x0200 to 0x0207. gl_ops holds the
 * GL stencil operations in the order of the cells of rows 2 to 4 of the field scene. That order is
 * KEEP, ZERO, REPLACE, INCR, DECR, INVERT, INCR_WRAP, and DECR_WRAP. That is not the order of their GL numbers,
 * and it is not the order of the table of the glStencilOp page.
 */
static const GLenum gl_funcs[8] = {GL_NEVER, GL_LESS, GL_EQUAL, GL_LEQUAL, GL_GREATER, GL_NOTEQUAL, GL_GEQUAL, GL_ALWAYS};
static const GLenum gl_ops[8] = {GL_KEEP, GL_ZERO, GL_REPLACE, GL_INCR, GL_DECR, GL_INVERT, GL_INCR_WRAP, GL_DECR_WRAP};

/*
 * Show the stencil value of each pixel in red. Pass k adds (2^k)/255 to red where bit k of the stencil is
 * set, with the stencil function EQUAL, the reference 2^k, the value mask 2^k, and the blend ONE, ONE.
 */
static void show_stencil(void) {
	int k;
	glDisable(GL_DEPTH_TEST);
	glEnable(GL_STENCIL_TEST);
	glEnable(GL_BLEND);
	glBlendFunc(GL_ONE, GL_ONE);
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	for (k = 0; k < 8; k++) {
		stencil_state(GL_EQUAL, 1 << k, (GLuint)(1 << k), GL_KEEP, GL_KEEP, GL_KEEP);
		glUniform1f(ds_z, 0.0f);
		glUniform4f(ds_color, (float)(1 << k) / 255.0f, 0.0f, 0.0f, 0.0f);
		draw_rect(-1.0f, -1.0f, 1.0f, 1.0f, 0.0f, 0.0f);
	}
	glDisable(GL_BLEND);
}

/*
 * The field scene draws one test for each value of each field of the DSA state in a grid of 8 x 8 cells
 * of 8 x 8 pixels. Cell (c, r) covers the pixels 8c to 8c+7 and 8r to 8r+7. A test that passes writes
 * green. At the end, red shows the stencil value of each pixel.
 * Row 0: the depth functions in GL order against the depths 0.75, 0.5, and 0.25 in the bands of rows
 *        0 to 2, 3 to 4, and 5 to 7 of a cell. Each test draws at 0.5 with the depth write off.
 * Row 1: the stencil functions in GL order with the reference 0x80 against 0x81, 0x80, and 0x7f in
 *        the same bands.
 * Row 2: the stencil operations in the order of gl_ops as the fail operation, with the function NEVER.
 * Row 3: the operations as the depth fail operation, with the depth function NEVER.
 * Row 4: the operations as the pass operation. In rows 2 to 4, rows 0 to 3 of a cell start at 0x00,
 *        rows 4 to 7 start at 0xff, and the reference is 0x5a.
 * Row 5: cells 0 to 3 test EQUAL with the reference and value mask 0x0f and 0xff, 0xff and 0xf0, 0x00
 *        and 0x00, and 0xff and 0x0f. Cells 4 to 7 replace with 0x5a and the write masks 0xff, 0x0f,
 *        0xf0, and 0x00. Rows 0 to 3 of a cell start at 0x0f, and rows 4 to 7 start at 0xf0.
 * Row 6: a front face over cells 0 to 3 and a back face over cells 4 to 7. The front face has ALWAYS
 *        and REPLACE on pass. The back face has NEVER and INVERT on fail. The reference is 0x5a.
 * Row 7: cell 0 writes the depth 0.25 and cell 1 does not. Then LESS at 0.4 draws over both cells.
 */
static void draw_dsafields(void) {
	static const float band_z[3] = {0.5f, 0.0f, -0.5f};
	static const GLint band_ref[3] = {0x81, 0x80, 0x7f};
	static const int band_y[4] = {0, 3, 5, 8};
	static const GLint row5_ref[4] = {0x0f, 0xff, 0x00, 0xff};
	static const GLuint row5_mask[4] = {0xff, 0xf0, 0x00, 0x0f};
	static const GLuint row5_write[4] = {0xff, 0x0f, 0xf0, 0x00};
	int i, b, r;

	ds_setup();
	attach_depth(0x88F0 /* GL_DEPTH24_STENCIL8_OES */, 1, 1);
	glClearDepthf(1.0f);
	glClearStencil(0);
	glClear(GL_DEPTH_BUFFER_BIT | GL_STENCIL_BUFFER_BIT);
	glEnable(GL_DEPTH_TEST);

	/* Row 0: store the depths of the bands, then test each function. */
	glColorMask(GL_FALSE, GL_FALSE, GL_FALSE, GL_FALSE);
	glDepthFunc(GL_ALWAYS);
	for (b = 0; b < 3; b++) {
		ds_quad(0, band_y[b], 64, band_y[b + 1], band_z[b], 0.0f, 0.0f, 0.0f, 0);
	}
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	glDepthMask(GL_FALSE);
	for (i = 0; i < 8; i++) {
		glDepthFunc(gl_funcs[i]);
		ds_quad(8 * i, 0, 8 * i + 8, 8, 0.0f, 0.0f, 1.0f, 0.0f, 0);
	}
	glDepthMask(GL_TRUE);
	glDepthFunc(GL_ALWAYS);

	/* Row 1: store the stencil values of the bands, then test each function. */
	glEnable(GL_STENCIL_TEST);
	glColorMask(GL_FALSE, GL_FALSE, GL_FALSE, GL_FALSE);
	for (b = 0; b < 3; b++) {
		stencil_state(GL_ALWAYS, band_ref[b], 0xff, GL_KEEP, GL_KEEP, GL_REPLACE);
		ds_quad(0, 8 + band_y[b], 64, 8 + band_y[b + 1], 0.0f, 0.0f, 0.0f, 0.0f, 0);
	}
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	for (i = 0; i < 8; i++) {
		stencil_state(gl_funcs[i], 0x80, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
		ds_quad(8 * i, 8, 8 * i + 8, 16, 0.0f, 0.0f, 1.0f, 0.0f, 0);
	}

	/* Rows 2 to 4: set rows 4 to 7 of each cell to 0xff, then apply each operation in each position. */
	glColorMask(GL_FALSE, GL_FALSE, GL_FALSE, GL_FALSE);
	stencil_state(GL_ALWAYS, 0xff, 0xff, GL_KEEP, GL_KEEP, GL_REPLACE);
	for (r = 2; r <= 4; r++) {
		ds_quad(0, 8 * r + 4, 64, 8 * r + 8, 0.0f, 0.0f, 0.0f, 0.0f, 0);
	}
	for (i = 0; i < 8; i++) {
		stencil_state(GL_NEVER, 0x5a, 0xff, gl_ops[i], GL_KEEP, GL_KEEP);
		ds_quad(8 * i, 16, 8 * i + 8, 24, 0.0f, 0.0f, 0.0f, 0.0f, 0);
	}
	glDepthFunc(GL_NEVER);
	for (i = 0; i < 8; i++) {
		stencil_state(GL_ALWAYS, 0x5a, 0xff, GL_KEEP, gl_ops[i], GL_KEEP);
		ds_quad(8 * i, 24, 8 * i + 8, 32, 0.0f, 0.0f, 0.0f, 0.0f, 0);
	}
	glDepthFunc(GL_ALWAYS);
	for (i = 0; i < 8; i++) {
		stencil_state(GL_ALWAYS, 0x5a, 0xff, GL_KEEP, GL_KEEP, gl_ops[i]);
		ds_quad(8 * i, 32, 8 * i + 8, 40, 0.0f, 0.0f, 0.0f, 0.0f, 0);
	}

	/* Row 5: set the starting values, then test the value masks and the write masks. */
	stencil_state(GL_ALWAYS, 0x0f, 0xff, GL_KEEP, GL_KEEP, GL_REPLACE);
	ds_quad(0, 40, 64, 44, 0.0f, 0.0f, 0.0f, 0.0f, 0);
	stencil_state(GL_ALWAYS, 0xf0, 0xff, GL_KEEP, GL_KEEP, GL_REPLACE);
	ds_quad(0, 44, 64, 48, 0.0f, 0.0f, 0.0f, 0.0f, 0);
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	for (i = 0; i < 4; i++) {
		stencil_state(GL_EQUAL, row5_ref[i], row5_mask[i], GL_KEEP, GL_KEEP, GL_KEEP);
		ds_quad(8 * i, 40, 8 * i + 8, 48, 0.0f, 0.0f, 1.0f, 0.0f, 0);
	}
	glColorMask(GL_FALSE, GL_FALSE, GL_FALSE, GL_FALSE);
	for (i = 0; i < 4; i++) {
		glStencilMask(row5_write[i]);
		stencil_state(GL_ALWAYS, 0x5a, 0xff, GL_KEEP, GL_KEEP, GL_REPLACE);
		ds_quad(32 + 8 * i, 40, 40 + 8 * i, 48, 0.0f, 0.0f, 0.0f, 0.0f, 0);
	}
	glStencilMask(0xff);

	/* Row 6: the two faces have other functions and operations, and the same reference and masks. */
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	glStencilFuncSeparate(GL_FRONT, GL_ALWAYS, 0x5a, 0xff);
	glStencilFuncSeparate(GL_BACK, GL_NEVER, 0x5a, 0xff);
	glStencilOpSeparate(GL_FRONT, GL_KEEP, GL_KEEP, GL_REPLACE);
	glStencilOpSeparate(GL_BACK, GL_INVERT, GL_KEEP, GL_KEEP);
	ds_quad(0, 48, 32, 56, 0.0f, 0.0f, 1.0f, 0.0f, 0);
	ds_quad(32, 48, 64, 56, 0.0f, 0.0f, 1.0f, 0.0f, 1);
	glDisable(GL_STENCIL_TEST);

	/* Row 7: the depth write on and off. */
	glColorMask(GL_FALSE, GL_FALSE, GL_FALSE, GL_FALSE);
	ds_quad(0, 56, 8, 64, -0.5f, 0.0f, 0.0f, 0.0f, 0);
	glDepthMask(GL_FALSE);
	ds_quad(8, 56, 16, 64, -0.5f, 0.0f, 0.0f, 0.0f, 0);
	glDepthMask(GL_TRUE);
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	glDepthFunc(GL_LESS);
	ds_quad(0, 56, 16, 64, -0.2f, 0.0f, 1.0f, 0.0f, 0);

	show_stencil();
	ds_finish();
}

/*
 * The reference scene writes the references 1, 2, 3, and 4 into four columns of 16 pixels with REPLACE.
 * Then the lower half draws one color with EQUAL and each reference. The upper half draws white with
 * LESS and the reference 2, so it passes where the stencil is 3 or 4. Both faces have the same reference.
 */
static void draw_stencilref(void) {
	static const float colors[4][3] = {{1.0f, 0.0f, 0.0f}, {0.0f, 1.0f, 0.0f}, {0.0f, 0.0f, 1.0f}, {1.0f, 1.0f, 0.0f}};
	int i;
	ds_setup();
	attach_depth(0x88F0 /* GL_DEPTH24_STENCIL8_OES */, 1, 1);
	glClearStencil(0);
	glClear(GL_STENCIL_BUFFER_BIT);
	glEnable(GL_STENCIL_TEST);
	glColorMask(GL_FALSE, GL_FALSE, GL_FALSE, GL_FALSE);
	for (i = 0; i < 4; i++) {
		stencil_state(GL_ALWAYS, i + 1, 0xff, GL_KEEP, GL_KEEP, GL_REPLACE);
		ds_quad(16 * i, 0, 16 * i + 16, 64, 0.0f, 0.0f, 0.0f, 0.0f, 0);
	}
	glColorMask(GL_TRUE, GL_TRUE, GL_TRUE, GL_TRUE);
	for (i = 0; i < 4; i++) {
		stencil_state(GL_EQUAL, i + 1, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
		ds_quad(0, 0, 64, 32, 0.0f, colors[i][0], colors[i][1], colors[i][2], 0);
	}
	stencil_state(GL_LESS, 2, 0xff, GL_KEEP, GL_KEEP, GL_KEEP);
	ds_quad(0, 32, 64, 64, 0.0f, 1.0f, 1.0f, 1.0f, 0);
	ds_finish();
}

/*
 * The second reference scene gives the front face the reference 1 and the back face the reference 2.
 * It draws a front face on the left half and a back face on the right half with ALWAYS and REPLACE.
 * Then it shows the stencil in red. Direct3D 11 has one reference for both faces, so the decoder
 * refuses the first draw.
 */
static void draw_stencilref2(void) {
	ds_setup();
	attach_depth(0x88F0 /* GL_DEPTH24_STENCIL8_OES */, 1, 1);
	glClearStencil(0);
	glClear(GL_STENCIL_BUFFER_BIT);
	glEnable(GL_STENCIL_TEST);
	glStencilFuncSeparate(GL_FRONT, GL_ALWAYS, 1, 0xff);
	glStencilFuncSeparate(GL_BACK, GL_ALWAYS, 2, 0xff);
	glStencilOp(GL_KEEP, GL_KEEP, GL_REPLACE);
	ds_quad(0, 0, 32, 64, 0.0f, 0.0f, 1.0f, 0.0f, 0);
	ds_quad(32, 0, 64, 64, 0.0f, 0.0f, 0.0f, 1.0f, 1);
	show_stencil();
	ds_finish();
}

/*
 * The depth texture scene draws the depths 0.2, 0.4, 0.6, and 0.8 into the four quadrants of a 64 x 64
 * DEPTH_COMPONENT texture of its own framebuffer object. Then it samples the texture with NEAREST
 * filters on a quad over the target. The sample is (d, d, d, 1).
 */
static void draw_depthtex(void) {
	static const float quad_z[4] = {-0.6f, -0.2f, 0.2f, 0.6f};
	GLint target_fb = 0;
	GLuint color, depth, fb, prog;
	int i;

	glGetIntegerv(GL_FRAMEBUFFER_BINDING, &target_fb);
	ds_setup();
	glGenTextures(1, &color);
	glBindTexture(GL_TEXTURE_2D, color);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, 64, 64, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	tex_params(GL_NEAREST, GL_NEAREST, GL_CLAMP_TO_EDGE, GL_CLAMP_TO_EDGE);
	glGenTextures(1, &depth);
	glBindTexture(GL_TEXTURE_2D, depth);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_DEPTH_COMPONENT, 64, 64, 0, GL_DEPTH_COMPONENT, GL_UNSIGNED_INT, NULL);
	tex_params(GL_NEAREST, GL_NEAREST, GL_CLAMP_TO_EDGE, GL_CLAMP_TO_EDGE);
	glGenFramebuffers(1, &fb);
	glBindFramebuffer(GL_FRAMEBUFFER, fb);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, color, 0);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_DEPTH_ATTACHMENT, GL_TEXTURE_2D, depth, 0);
	gl_check("depth texture");
	if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
		fprintf(stderr, "framebuffer with a depth texture is not complete\n");
		exit(1);
	}
	glViewport(0, 0, 64, 64);
	glClearDepthf(1.0f);
	glClear(GL_COLOR_BUFFER_BIT | GL_DEPTH_BUFFER_BIT);
	glEnable(GL_DEPTH_TEST);
	glDepthFunc(GL_ALWAYS);
	for (i = 0; i < 4; i++) {
		ds_quad(32 * (i % 2), 32 * (i / 2), 32 * (i % 2) + 32, 32 * (i / 2) + 32, quad_z[i], 1.0f, 1.0f, 1.0f, 0);
	}
	glDisable(GL_DEPTH_TEST);

	glBindFramebuffer(GL_FRAMEBUFFER, (GLuint)target_fb);
	prog = tex_program(tex_fragment_src);
	glUseProgram(prog);
	glBindTexture(GL_TEXTURE_2D, depth);
	draw_rect(-1.0f, -1.0f, 1.0f, 1.0f, 0.0f, 1.0f);
	ds_finish();
}

/*
 * The offset scene clears the depth to 1 and draws a red quad at the depth 0.5 with LESS. Then it turns
 * the depth test off and GL_POLYGON_OFFSET_FILL on. A green quad on the left half has glPolygonOffset(-1,
 * -1), and a blue quad on the upper right quarter has glPolygonOffset(2, 0.5). Without the depth test,
 * the offset changes no pixel. The framebuffer object has a DEPTH_COMPONENT16 renderbuffer.
 */
static void draw_offset(void) {
	ds_setup();
	attach_depth(GL_DEPTH_COMPONENT16, 1, 0);
	glClearDepthf(1.0f);
	glClear(GL_DEPTH_BUFFER_BIT);
	glEnable(GL_DEPTH_TEST);
	glDepthFunc(GL_LESS);
	ds_quad(0, 0, 64, 64, 0.0f, 1.0f, 0.0f, 0.0f, 0);
	glDisable(GL_DEPTH_TEST);
	glEnable(GL_POLYGON_OFFSET_FILL);
	glPolygonOffset(-1.0f, -1.0f);
	ds_quad(0, 0, 32, 64, 0.0f, 0.0f, 1.0f, 0.0f, 0);
	glPolygonOffset(2.0f, 0.5f);
	ds_quad(32, 32, 64, 64, 0.0f, 0.0f, 0.0f, 1.0f, 0);
	glDisable(GL_POLYGON_OFFSET_FILL);
	glPolygonOffset(0.0f, 0.0f);
	ds_finish();
}

/*
 * The second offset scene draws a decal. It clears the depth to 1 and draws a red quad at the depth 0.5
 * with LESS. Then a green quad on the left half has the same depth, GL_POLYGON_OFFSET_FILL, and
 * glPolygonOffset(-1, -1). The offset moves the green quad to the front, so LESS passes. The decoder does
 * not give the offset to Direct3D 11, so it refuses the green draw.
 */
static void draw_offset2(void) {
	ds_setup();
	attach_depth(GL_DEPTH_COMPONENT16, 1, 0);
	glClearDepthf(1.0f);
	glClear(GL_DEPTH_BUFFER_BIT);
	glEnable(GL_DEPTH_TEST);
	glDepthFunc(GL_LESS);
	ds_quad(0, 0, 64, 64, 0.0f, 1.0f, 0.0f, 0.0f, 0);
	glEnable(GL_POLYGON_OFFSET_FILL);
	glPolygonOffset(-1.0f, -1.0f);
	ds_quad(0, 0, 32, 64, 0.0f, 0.0f, 1.0f, 0.0f, 0);
	glDisable(GL_POLYGON_OFFSET_FILL);
	glPolygonOffset(0.0f, 0.0f);
	ds_finish();
}

/*
 * The copy scenes paint a 64 x 64 source with a gradient and copy a box of it into a texture with
 * glCopyTexSubImage2D or glCopyTexImage2D. Mesa sends one BLIT for each copy. Then each scene draws
 * the copied texture texel for texel on the target. Each pixel of the gradient has its own red and
 * green, and blue differs from red. So a wrong row, a wrong column, or a wrong channel order shows.
 * Alpha 0.75 differs from 1, so the copy into an RGB texture shows the rule for the unused byte.
 */
static const char gradient_fragment_src[] =
	"precision highp float;\n"
	"varying vec2 uv;\n"
	"void main() {\n"
	"  gl_FragColor = vec4(uv.x, uv.y, 0.25, 0.75);\n"
	"}\n";

static void print_grid_pixels(const int (*extra)[2], int n);

/* The EGL objects of main, for the copy scene that draws into a pbuffer. */
static EGLDisplay copy_display;
static EGLConfig copy_config;
static EGLContext copy_ctx;

/* The framebuffer object of the RGB texture of the copyrgb scene, which print_copyrgb_pixels reads. */
static GLuint copy_rgb_fb;

/* The texel of the destination textures before the copy. */
static const unsigned char copy_fill[4] = {30, 60, 90, 120};

/*
 * Create a w x h texture of the format with each texel set to copy_fill, with NEAREST filters and
 * CLAMP_TO_EDGE wraps. The format is GL_RGBA or GL_RGB.
 */
static GLuint filled_texture(GLenum format, int w, int h) {
	static unsigned char texels[64 * 64 * 4];
	int bpp = format == GL_RGB ? 3 : 4;
	int i, k;
	GLuint tex;
	for (i = 0; i < w * h; i++) {
		for (k = 0; k < bpp; k++) {
			texels[bpp * i + k] = copy_fill[k];
		}
	}
	glGenTextures(1, &tex);
	glBindTexture(GL_TEXTURE_2D, tex);
	glPixelStorei(GL_UNPACK_ALIGNMENT, 1);
	glTexImage2D(GL_TEXTURE_2D, 0, (GLint)format, w, h, 0, format, GL_UNSIGNED_BYTE, texels);
	tex_params(GL_NEAREST, GL_NEAREST, GL_CLAMP_TO_EDGE, GL_CLAMP_TO_EDGE);
	gl_check("filled texture");
	return tex;
}

/* Create a framebuffer object with the texture as color 0, bind it, and return it. */
static GLuint texture_framebuffer(GLuint tex) {
	GLuint fb;
	glGenFramebuffers(1, &fb);
	glBindFramebuffer(GL_FRAMEBUFFER, fb);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, tex, 0);
	gl_check("texture framebuffer");
	if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
		fprintf(stderr, "framebuffer of texture %u is not complete\n", tex);
		exit(1);
	}
	return fb;
}

/* Paint the bound 64 x 64 framebuffer with the gradient. */
static void paint_gradient(void) {
	glViewport(0, 0, 64, 64);
	glUseProgram(tex_program(gradient_fragment_src));
	draw_rect(-1.0f, -1.0f, 1.0f, 1.0f, 0.0f, 1.0f);
	gl_check("gradient");
}

/*
 * Make a 64 x 64 RGBA texture with its framebuffer object, leave the framebuffer bound, and paint the
 * gradient. Return the texture.
 */
static GLuint gradient_source(void) {
	GLuint src;
	glGenTextures(1, &src);
	glBindTexture(GL_TEXTURE_2D, src);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, 64, 64, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	tex_params(GL_NEAREST, GL_NEAREST, GL_CLAMP_TO_EDGE, GL_CLAMP_TO_EDGE);
	texture_framebuffer(src);
	paint_gradient();
	return src;
}

/* Bind the target framebuffer and draw the texture texel for texel on the pixels x0 to x0+w-1 and y0 to y0+h-1. */
static void show_copy(GLint target_fb, GLuint tex, int x0, int y0, int w, int h) {
	glBindFramebuffer(GL_FRAMEBUFFER, (GLuint)target_fb);
	glViewport(0, 0, 64, 64);
	glUseProgram(tex_program(tex_fragment_src));
	glBindTexture(GL_TEXTURE_2D, tex);
	draw_rect((float)x0 / 32.0f - 1.0f, (float)y0 / 32.0f - 1.0f, (float)(x0 + w) / 32.0f - 1.0f,
	          (float)(y0 + h) / 32.0f - 1.0f, 0.0f, 1.0f);
	gl_check("show copy");
}

/*
 * The copysub scene copies 24 x 20 pixels at (12, 16) of the source to (8, 4) of an RGBA texture. It
 * uses glCopyTexSubImage2D, and then it draws the whole texture on the target.
 */
static void draw_copysub(void) {
	GLint target_fb = 0;
	GLuint dst;
	glGetIntegerv(GL_FRAMEBUFFER_BINDING, &target_fb);
	cell_buffer();
	dst = filled_texture(GL_RGBA, 64, 64);
	gradient_source();
	glBindTexture(GL_TEXTURE_2D, dst);
	glCopyTexSubImage2D(GL_TEXTURE_2D, 0, 8, 4, 12, 16, 24, 20);
	gl_check("glCopyTexSubImage2D");
	show_copy(target_fb, dst, 0, 0, 64, 64);
}

/*
 * The copyimg scene copies 32 x 16 pixels at (20, 10) of the source into a new RGBA texture with
 * glCopyTexImage2D. Then it draws the new texture at (8, 40) of the target.
 */
static void draw_copyimg(void) {
	GLint target_fb = 0;
	GLuint dst;
	glGetIntegerv(GL_FRAMEBUFFER_BINDING, &target_fb);
	cell_buffer();
	gradient_source();
	glGenTextures(1, &dst);
	glBindTexture(GL_TEXTURE_2D, dst);
	tex_params(GL_NEAREST, GL_NEAREST, GL_CLAMP_TO_EDGE, GL_CLAMP_TO_EDGE);
	glCopyTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, 20, 10, 32, 16, 0);
	gl_check("glCopyTexImage2D");
	show_copy(target_fb, dst, 8, 40, 32, 16);
}

/*
 * The copyrgb scene copies 28 x 18 pixels at (20, 8) of the RGBA source to (6, 10) of an RGB texture.
 * It uses glCopyTexSubImage2D, and then it draws the whole texture on the target.
 * print_copyrgb_pixels also reads the RGB texture through its own framebuffer object.
 */
static void draw_copyrgb(void) {
	GLint target_fb = 0;
	GLuint dst;
	glGetIntegerv(GL_FRAMEBUFFER_BINDING, &target_fb);
	cell_buffer();
	dst = filled_texture(GL_RGB, 64, 64);
	copy_rgb_fb = texture_framebuffer(dst);
	gradient_source();
	glBindTexture(GL_TEXTURE_2D, dst);
	glCopyTexSubImage2D(GL_TEXTURE_2D, 0, 6, 10, 20, 8, 28, 18);
	gl_check("glCopyTexSubImage2D into RGB");
	show_copy(target_fb, dst, 0, 0, 64, 64);
}

/*
 * The copypb scene paints the gradient into a 64 x 64 pbuffer surface with alpha. Then it copies 24 x 20
 * pixels at (12, 16) of the pbuffer to (8, 4) of an RGBA texture with glCopyTexSubImage2D. It draws the
 * whole texture on the target. Mesa keeps the pbuffer upside down in B8G8R8A8, so the copy flips the
 * rows and swaps the channels.
 */
static void draw_copypb(void) {
	static const EGLint attribs[] = {EGL_WIDTH, 64, EGL_HEIGHT, 64, EGL_NONE};
	GLint target_fb = 0;
	GLuint dst;
	EGLSurface pb;
	glGetIntegerv(GL_FRAMEBUFFER_BINDING, &target_fb);
	pb = eglCreatePbufferSurface(copy_display, copy_config, attribs);
	if (pb == EGL_NO_SURFACE) {
		egl_fail("eglCreatePbufferSurface");
	}
	if (!eglMakeCurrent(copy_display, pb, pb, copy_ctx)) {
		egl_fail("eglMakeCurrent");
	}
	cell_buffer();
	dst = filled_texture(GL_RGBA, 64, 64);
	glBindFramebuffer(GL_FRAMEBUFFER, 0);
	paint_gradient();
	glBindTexture(GL_TEXTURE_2D, dst);
	glCopyTexSubImage2D(GL_TEXTURE_2D, 0, 8, 4, 12, 16, 24, 20);
	gl_check("glCopyTexSubImage2D from the pbuffer");
	show_copy(target_fb, dst, 0, 0, 64, 64);
}

/*
 * The mipmap scene paints the gradient into a 64 x 64 RGBA texture and calls glGenerateMipmap. Mesa
 * makes the texture again with 6 levels after level 0. It sends RESOURCE_COPY_REGION for level 0 and
 * one BLIT with the linear filter for each other level. The decoder refuses the texture with levels,
 * so the scene records the words of these commands. Then the scene draws the texture on 16 x 16
 * pixels at (8, 8) with the min filter NEAREST_MIPMAP_NEAREST, which reads level 2.
 */
static void draw_mipmap(void) {
	GLint target_fb = 0;
	GLuint src;
	glGetIntegerv(GL_FRAMEBUFFER_BINDING, &target_fb);
	cell_buffer();
	src = gradient_source();
	glBindTexture(GL_TEXTURE_2D, src);
	glGenerateMipmap(GL_TEXTURE_2D);
	tex_params(GL_NEAREST_MIPMAP_NEAREST, GL_NEAREST, GL_CLAMP_TO_EDGE, GL_CLAMP_TO_EDGE);
	gl_check("glGenerateMipmap");
	show_copy(target_fb, src, 8, 8, 16, 16);
}

/* Print every fourth pixel of the target, then of the RGB texture of the copyrgb scene after the line "rgb". */
static void print_copyrgb_pixels(void) {
	print_grid_pixels(NULL, 0);
	glBindFramebuffer(GL_FRAMEBUFFER, copy_rgb_fb);
	printf("rgb\n");
	print_grid_pixels(NULL, 0);
}

/* Print every fourth pixel of the target. */
static void print_copy_pixels(void) {
	print_grid_pixels(NULL, 0);
}

/* A copy scene: its argument, its draw function, and its print function. */
struct copy_scene {
	const char *name;
	void (*draw)(void);
	void (*print)(void);
};

static const struct copy_scene copy_scenes[] = {
	{"copysub", draw_copysub, print_copy_pixels},
	{"copyimg", draw_copyimg, print_copy_pixels},
	{"copyrgb", draw_copyrgb, print_copyrgb_pixels},
	{"copypb", draw_copypb, print_copy_pixels},
	{"mipmap", draw_mipmap, print_copy_pixels},
};

/* Return the copy scene of the argument, or NULL. */
static const struct copy_scene *find_copy_scene(const char *name) {
	size_t i;
	for (i = 0; i < sizeof copy_scenes / sizeof copy_scenes[0]; i++) {
		if (strcmp(copy_scenes[i].name, name) == 0) {
			return &copy_scenes[i];
		}
	}
	return NULL;
}

/*
 * The vertex scenes read vertex attributes in the forms that change the vertex elements of Mesa. Each
 * draw covers whole cells of draw_cell, and the color of a cell shows the values of the attribute.
 */
static const char attr_vertex_src[] =
	"attribute vec2 a;\n"
	"attribute vec4 c;\n"
	"uniform vec4 k;\n"
	"uniform vec4 base;\n"
	"varying vec4 v;\n"
	"void main() {\n"
	"  v = c * k + base;\n"
	"  gl_Position = vec4(a, 0.0, 1.0);\n"
	"}\n";

static const char instance_vertex_src[] =
	"attribute vec2 a;\n"
	"attribute vec2 o;\n"
	"attribute vec4 c;\n"
	"varying vec4 v;\n"
	"void main() {\n"
	"  v = c;\n"
	"  gl_Position = vec4(a + o, 0.0, 1.0);\n"
	"}\n";

static const char color_fragment_src[] =
	"precision mediump float;\n"
	"varying vec4 v;\n"
	"void main() {\n"
	"  gl_FragColor = v;\n"
	"}\n";

/* Link the program of the two sources. Attribute i of names gets the location i. */
static GLuint link_program(const char *vs_src, const char *fs_src, const char *const *names, int n) {
	GLuint prog = glCreateProgram();
	GLint linked = GL_FALSE;
	int i;
	glAttachShader(prog, compile(GL_VERTEX_SHADER, vs_src));
	glAttachShader(prog, compile(GL_FRAGMENT_SHADER, fs_src));
	for (i = 0; i < n; i++) {
		glBindAttribLocation(prog, (GLuint)i, names[i]);
	}
	glLinkProgram(prog);
	glGetProgramiv(prog, GL_LINK_STATUS, &linked);
	if (!linked) {
		char log[1024];
		glGetProgramInfoLog(prog, sizeof log, NULL, log);
		fprintf(stderr, "program: %s\n", log);
		exit(1);
	}
	glUseProgram(prog);
	return prog;
}

/* Make a vertex buffer of the corners of cell (c, r) as two triangles, and read attribute 0 from it. */
static GLuint corner_buffer(int c, int r) {
	float x0 = -1.0f + 0.5f * (float)c, y0 = -1.0f + 0.5f * (float)r;
	float x1 = x0 + 0.5f, y1 = y0 + 0.5f;
	float v[] = {x0, y0, x1, y0, x1, y1, x0, y0, x1, y1, x0, y1};
	GLuint vb;
	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glBufferData(GL_ARRAY_BUFFER, sizeof v, v, GL_STATIC_DRAW);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 0, (void *)0);
	glEnableVertexAttribArray(0);
	return vb;
}

/* One form of a vertex attribute: the GL type, the number of components, and the normalized flag. */
struct attr_form {
	GLenum type;
	GLint size;
	GLboolean normalized;
};

/*
 * The forms of the vformats scene, one for each cell in the order of the cells. The first twelve are
 * the forms of the search for format 53. The last four are the normalized bytes.
 */
static const struct attr_form attr_forms[16] = {
	{GL_SHORT, 2, GL_FALSE},          {GL_SHORT, 2, GL_TRUE},          {GL_SHORT, 4, GL_FALSE},          {GL_SHORT, 4, GL_TRUE},
	{GL_UNSIGNED_SHORT, 2, GL_FALSE}, {GL_UNSIGNED_SHORT, 2, GL_TRUE}, {GL_UNSIGNED_SHORT, 4, GL_FALSE}, {GL_UNSIGNED_SHORT, 4, GL_TRUE},
	{GL_BYTE, 2, GL_FALSE},           {GL_BYTE, 4, GL_FALSE},          {GL_UNSIGNED_BYTE, 2, GL_FALSE},  {GL_UNSIGNED_BYTE, 4, GL_FALSE},
	{GL_BYTE, 2, GL_TRUE},            {GL_BYTE, 4, GL_TRUE},           {GL_UNSIGNED_BYTE, 2, GL_TRUE},   {GL_UNSIGNED_BYTE, 4, GL_TRUE},
};

/* The values of the vformats scene, before the type of a form scales them. The colors are 40 80 120 100. */
static const int attr_values[4] = {40, 80, 120, 100};

/* Return the name of a GL type of attr_forms. */
static const char *type_name(GLenum type) {
	switch (type) {
	case GL_SHORT:
		return "GL_SHORT";
	case GL_UNSIGNED_SHORT:
		return "GL_UNSIGNED_SHORT";
	case GL_BYTE:
		return "GL_BYTE";
	}
	return "GL_UNSIGNED_BYTE";
}

/*
 * Write six vertices of the form f into p, each with the components of attr_values. A normalized form
 * stores the value that reads as attr_values / 255. Return the bytes of one vertex.
 */
static int attr_vertices(const struct attr_form *f, unsigned char *p) {
	int bytes = f->type == GL_SHORT || f->type == GL_UNSIGNED_SHORT ? 2 : 1;
	int i, j;
	for (i = 0; i < 6; i++) {
		for (j = 0; j < f->size; j++) {
			int v = attr_values[j];
			unsigned char *q = p + bytes * (f->size * i + j);
			if (f->normalized && f->type == GL_UNSIGNED_SHORT) {
				v *= 257;
			} else if (f->normalized && f->type == GL_SHORT) {
				v *= 128;
			} else if (f->normalized && f->type == GL_BYTE) {
				v /= 2;
			}
			if (bytes == 2) {
				unsigned short s = (unsigned short)v;
				memcpy(q, &s, 2);
			} else {
				*q = (unsigned char)v;
			}
		}
	}
	return bytes * f->size;
}

/*
 * The vformats scene draws cell i with the form i of attr_forms as attribute 1. It prints each form
 * before the pixels. The color of a cell is c / 255 for a form that is not normalized, and c for a
 * normalized form.
 */
static void draw_vformats(void) {
	static const char *const names[] = {"a", "c"};
	GLuint prog = link_program(attr_vertex_src, color_fragment_src, names, 2);
	GLint k = glGetUniformLocation(prog, "k");
	unsigned char data[6 * 4 * 2];
	GLuint vb;
	int i;
	glUniform4f(glGetUniformLocation(prog, "base"), 0.0f, 0.0f, 0.0f, 0.0f);
	for (i = 0; i < 16; i++) {
		const struct attr_form *f = &attr_forms[i];
		float scale = f->normalized ? 1.0f : 1.0f / 255.0f;
		int stride;
		printf("form %d: %s size %d normalized %d\n", i, type_name(f->type), f->size, f->normalized);
		corner_buffer(i % 4, i / 4);
		stride = attr_vertices(f, data);
		glGenBuffers(1, &vb);
		glBindBuffer(GL_ARRAY_BUFFER, vb);
		glBufferData(GL_ARRAY_BUFFER, 6 * stride, data, GL_STATIC_DRAW);
		glVertexAttribPointer(1, f->size, f->type, f->normalized, 0, (void *)0);
		glEnableVertexAttribArray(1);
		glUniform4f(k, scale, scale, scale, scale);
		glDrawArrays(GL_TRIANGLES, 0, 6);
		gl_check("vformats cell");
	}
}

/*
 * The constattr scene reads attribute 1 from glVertexAttrib4f with its array disabled, beside the array
 * of attribute 0. Cell (0, 0) has the constant 0.2 0.4 0.6 0.8, and cell (1, 0) has 1 0.6 0.2 1.
 */
static void draw_constattr(void) {
	static const char *const names[] = {"a", "c"};
	GLuint prog = link_program(attr_vertex_src, color_fragment_src, names, 2);
	glUniform4f(glGetUniformLocation(prog, "k"), 1.0f, 1.0f, 1.0f, 1.0f);
	glUniform4f(glGetUniformLocation(prog, "base"), 0.0f, 0.0f, 0.0f, 0.0f);
	glDisableVertexAttribArray(1);
	corner_buffer(0, 0);
	glVertexAttrib4f(1, 0.2f, 0.4f, 0.6f, 0.8f);
	glDrawArrays(GL_TRIANGLES, 0, 6);
	corner_buffer(1, 0);
	glVertexAttrib4f(1, 1.0f, 0.6f, 0.2f, 1.0f);
	glDrawArrays(GL_TRIANGLES, 0, 6);
	gl_check("constattr cells");
}

/* One vertex of the interleaved buffer of the ushort2 scene: a position and two unsigned shorts. */
struct ushort2_vertex {
	float a[2];
	unsigned short c[2];
};

/* The functions of GL_OES_vertex_array_object. */
static PFNGLGENVERTEXARRAYSOESPROC gen_vertex_arrays;
static PFNGLBINDVERTEXARRAYOESPROC bind_vertex_array;

/* The kinds of the interleaved draws of the ushort2 scene. */
enum interleave {
	interleave_buffer, /* one vertex buffer object */
	interleave_vao,    /* one vertex buffer object in a new vertex array object */
	interleave_client, /* one client array in the memory of the program, without a vertex buffer object */
};

/*
 * Draw cell (col, row) from one array that interleaves the position and the two unsigned shorts (x, y).
 * The kind selects where the array is.
 */
static void draw_ushort2_interleaved(int col, int row, unsigned short x, unsigned short y, enum interleave kind) {
	float x0 = -1.0f + 0.5f * (float)col, y0 = -1.0f + 0.5f * (float)row;
	float x1 = x0 + 0.5f, y1 = y0 + 0.5f;
	const float corners[6][2] = {{x0, y0}, {x1, y0}, {x1, y1}, {x0, y0}, {x1, y1}, {x0, y1}};
	struct ushort2_vertex v[6];
	const char *base = NULL;
	GLuint vb, va;
	int i;
	for (i = 0; i < 6; i++) {
		v[i].a[0] = corners[i][0];
		v[i].a[1] = corners[i][1];
		v[i].c[0] = x;
		v[i].c[1] = y;
	}
	if (kind == interleave_vao) {
		gen_vertex_arrays(1, &va);
		bind_vertex_array(va);
	}
	if (kind == interleave_client) {
		glBindBuffer(GL_ARRAY_BUFFER, 0);
		base = (const char *)v;
	} else {
		glGenBuffers(1, &vb);
		glBindBuffer(GL_ARRAY_BUFFER, vb);
		glBufferData(GL_ARRAY_BUFFER, sizeof v, v, GL_STATIC_DRAW);
	}
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, sizeof v[0], base);
	glVertexAttribPointer(1, 2, GL_UNSIGNED_SHORT, GL_FALSE, sizeof v[0], base + 2 * sizeof(float));
	glEnableVertexAttribArray(0);
	glEnableVertexAttribArray(1);
	glDrawArrays(GL_TRIANGLES, 0, 6);
	if (kind == interleave_vao) {
		bind_vertex_array(0);
	}
}

/* Draw cell (col, 0) with the two unsigned shorts (x, y) in their own buffer, beside the buffer of the positions. */
static void draw_ushort2_separate(int col, unsigned short x, unsigned short y) {
	unsigned short c[12];
	GLuint vb;
	int i;
	for (i = 0; i < 6; i++) {
		c[2 * i] = x;
		c[2 * i + 1] = y;
	}
	corner_buffer(col, 0);
	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glBufferData(GL_ARRAY_BUFFER, sizeof c, c, GL_STATIC_DRAW);
	glVertexAttribPointer(1, 2, GL_UNSIGNED_SHORT, GL_FALSE, 0, (void *)0);
	glEnableVertexAttribArray(1);
	glDrawArrays(GL_TRIANGLES, 0, 6);
}

/*
 * The ushort2 scene reads attribute 1 as two unsigned shorts that are not normalized, so the shader gets
 * the values as floats, and z 0 and w 1. The color is (x * k.x, y * k.y, 0, 1).
 * Cell (0, 0): (40, 80) with k 1/255 in a buffer of its own. Cell (1, 0): (1000, 60000) with k 1/4000
 * and 1/240000. Cells (2, 0), (3, 0), and (0, 1): (120, 200), (250, 5), and (30, 160) with k 1/255,
 * interleaved with the position in one array. Cell (3, 0) uses a vertex array object, and cell (0, 1)
 * uses a client array.
 */
static void draw_ushort2(void) {
	static const char *const names[] = {"a", "c"};
	GLuint prog = link_program(attr_vertex_src, color_fragment_src, names, 2);
	GLint k = glGetUniformLocation(prog, "k");
	gen_vertex_arrays = (PFNGLGENVERTEXARRAYSOESPROC)eglGetProcAddress("glGenVertexArraysOES");
	bind_vertex_array = (PFNGLBINDVERTEXARRAYOESPROC)eglGetProcAddress("glBindVertexArrayOES");
	if (gen_vertex_arrays == NULL || bind_vertex_array == NULL) {
		fprintf(stderr, "eglGetProcAddress: a function of GL_OES_vertex_array_object is missing\n");
		exit(1);
	}
	glUniform4f(glGetUniformLocation(prog, "base"), 0.0f, 0.0f, 0.0f, 0.0f);
	glUniform4f(k, 1.0f / 255.0f, 1.0f / 255.0f, 1.0f, 1.0f);
	draw_ushort2_separate(0, 40, 80);
	glUniform4f(k, 1.0f / 4000.0f, 1.0f / 240000.0f, 1.0f, 1.0f);
	draw_ushort2_separate(1, 1000, 60000);
	glUniform4f(k, 1.0f / 255.0f, 1.0f / 255.0f, 1.0f, 1.0f);
	draw_ushort2_interleaved(2, 0, 120, 200, interleave_buffer);
	draw_ushort2_interleaved(3, 0, 250, 5, interleave_vao);
	draw_ushort2_interleaved(0, 1, 30, 160, interleave_client);
	gl_check("ushort2 cells");
}

/* The functions of GL_EXT_instanced_arrays. */
static PFNGLVERTEXATTRIBDIVISOREXTPROC attrib_divisor;
static PFNGLDRAWARRAYSINSTANCEDEXTPROC draw_arrays_instanced;
static PFNGLDRAWELEMENTSINSTANCEDEXTPROC draw_elements_instanced;

/* Load the functions of GL_EXT_instanced_arrays, or exit. */
static void load_instancing(void) {
	attrib_divisor = (PFNGLVERTEXATTRIBDIVISOREXTPROC)eglGetProcAddress("glVertexAttribDivisorEXT");
	draw_arrays_instanced = (PFNGLDRAWARRAYSINSTANCEDEXTPROC)eglGetProcAddress("glDrawArraysInstancedEXT");
	draw_elements_instanced = (PFNGLDRAWELEMENTSINSTANCEDEXTPROC)eglGetProcAddress("glDrawElementsInstancedEXT");
	if (attrib_divisor == NULL || draw_arrays_instanced == NULL || draw_elements_instanced == NULL) {
		fprintf(stderr, "eglGetProcAddress: a function of GL_EXT_instanced_arrays is missing\n");
		exit(1);
	}
}

/* One instance: the offset of the quad in NDC and its color. */
struct instance {
	float o[2];
	float c[4];
};

/*
 * Upload the instances to a new buffer. Attribute 1 reads the offsets with the divisor div_o, and
 * attribute 2 reads the colors with the divisor div_c.
 */
static void instance_buffer(const struct instance *list, int n, GLuint div_o, GLuint div_c) {
	GLuint vb;
	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glBufferData(GL_ARRAY_BUFFER, (GLsizeiptr)(n * (int)sizeof *list), list, GL_STATIC_DRAW);
	glVertexAttribPointer(1, 2, GL_FLOAT, GL_FALSE, sizeof *list, (void *)0);
	glVertexAttribPointer(2, 4, GL_FLOAT, GL_FALSE, sizeof *list, (void *)(2 * sizeof(float)));
	glEnableVertexAttribArray(1);
	glEnableVertexAttribArray(2);
	attrib_divisor(1, div_o);
	attrib_divisor(2, div_c);
}

/*
 * The instanced scene draws the quad of cell (0, 0) with the offset and the color of each instance.
 * Row 0: glDrawArraysInstancedEXT with 4 instances and the divisor 1.
 * Row 1: one instance in cell 0, glDrawArrays with the divisor 1 in cell 1, and 0 instances in cell 2.
 * Row 2: glDrawElementsInstancedEXT with 2 instances.
 * Row 3: 4 instances with the divisor 1 for the offset and 2 for the color.
 */
static void draw_instanced(void) {
	static const char *const names[] = {"a", "o", "c"};
	static const struct instance row0[4] = {
		{{0.0f, 0.0f}, {1.0f, 0.0f, 0.0f, 1.0f}}, {{0.5f, 0.0f}, {0.0f, 1.0f, 0.0f, 1.0f}},
		{{1.0f, 0.0f}, {0.0f, 0.0f, 1.0f, 1.0f}}, {{1.5f, 0.0f}, {1.0f, 1.0f, 0.0f, 1.0f}},
	};
	static const struct instance one[1] = {{{0.0f, 0.5f}, {0.2f, 0.4f, 0.6f, 1.0f}}};
	static const struct instance plain[2] = {{{0.5f, 0.5f}, {0.8f, 0.6f, 0.4f, 1.0f}}, {{1.5f, 0.5f}, {1.0f, 1.0f, 1.0f, 1.0f}}};
	static const struct instance none[1] = {{{1.0f, 0.5f}, {1.0f, 1.0f, 1.0f, 1.0f}}};
	static const struct instance row2[2] = {{{0.0f, 1.0f}, {0.0f, 1.0f, 1.0f, 1.0f}}, {{0.5f, 1.0f}, {1.0f, 0.0f, 1.0f, 1.0f}}};
	static const struct instance row3[4] = {
		{{0.0f, 1.5f}, {0.4f, 0.0f, 0.0f, 1.0f}}, {{0.5f, 1.5f}, {0.0f, 0.4f, 0.0f, 1.0f}},
		{{1.0f, 1.5f}, {1.0f, 1.0f, 1.0f, 1.0f}}, {{1.5f, 1.5f}, {1.0f, 1.0f, 1.0f, 1.0f}},
	};
	static const unsigned short indices[6] = {0, 1, 2, 0, 2, 3};
	static const float quad[8] = {-1.0f, -1.0f, -0.5f, -1.0f, -0.5f, -0.5f, -1.0f, -0.5f};
	GLuint ib, qb;

	load_instancing();
	link_program(instance_vertex_src, color_fragment_src, names, 3);
	corner_buffer(0, 0);
	instance_buffer(row0, 4, 1, 1);
	draw_arrays_instanced(GL_TRIANGLES, 0, 6, 4);
	gl_check("instanced row 0");

	corner_buffer(0, 0);
	instance_buffer(one, 1, 1, 1);
	draw_arrays_instanced(GL_TRIANGLES, 0, 6, 1);
	instance_buffer(plain, 2, 1, 1);
	glDrawArrays(GL_TRIANGLES, 0, 6);
	instance_buffer(none, 1, 1, 1);
	draw_arrays_instanced(GL_TRIANGLES, 0, 6, 0);
	gl_check("instanced row 1");

	glGenBuffers(1, &qb);
	glBindBuffer(GL_ARRAY_BUFFER, qb);
	glBufferData(GL_ARRAY_BUFFER, sizeof quad, quad, GL_STATIC_DRAW);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 0, (void *)0);
	glGenBuffers(1, &ib);
	glBindBuffer(GL_ELEMENT_ARRAY_BUFFER, ib);
	glBufferData(GL_ELEMENT_ARRAY_BUFFER, sizeof indices, indices, GL_STATIC_DRAW);
	instance_buffer(row2, 2, 1, 1);
	draw_elements_instanced(GL_TRIANGLES, 6, GL_UNSIGNED_SHORT, (void *)0, 2);
	gl_check("instanced row 2");

	corner_buffer(0, 0);
	instance_buffer(row3, 4, 1, 2);
	draw_arrays_instanced(GL_TRIANGLES, 0, 6, 4);
	attrib_divisor(1, 0);
	attrib_divisor(2, 0);
	gl_check("instanced row 3");
}

/*
 * The lines scene draws each mode of GL ES in its own cell. The size of a point and the width of a line
 * are 1 pixel, the largest values of the capsets.
 */
static const char line_vertex_src[] =
	"attribute vec2 a;\n"
	"attribute vec4 c;\n"
	"varying vec4 v;\n"
	"void main() {\n"
	"  v = c;\n"
	"  gl_PointSize = 1.0;\n"
	"  gl_Position = vec4(a / 32.0 - 1.0, 0.0, 1.0);\n"
	"}\n";

/* One vertex of the lines scene: a position in pixels and a color. */
struct line_vertex {
	float x, y;
	float r, g, b;
};

/* A vertex at the center of the pixel (x, y). */
#define AT(x, y, r, g, b) {(x) + 0.5f, (y) + 0.5f, (r), (g), (b)}

/*
 * Upload the vertices to a new buffer and draw n of them with the mode. The argument size is the size of
 * the list in bytes. A null list of indexes draws the vertices in their order.
 */
static void draw_mode(GLenum mode, const struct line_vertex *list, int size, const unsigned short *indexes, int n) {
	GLuint vb, ib = 0;
	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glBufferData(GL_ARRAY_BUFFER, size, list, GL_STATIC_DRAW);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, sizeof *list, (void *)0);
	glVertexAttribPointer(1, 3, GL_FLOAT, GL_FALSE, sizeof *list, (void *)(2 * sizeof(float)));
	glEnableVertexAttribArray(0);
	glEnableVertexAttribArray(1);
	if (indexes == NULL) {
		glDrawArrays(mode, 0, n);
		return;
	}
	glGenBuffers(1, &ib);
	glBindBuffer(GL_ELEMENT_ARRAY_BUFFER, ib);
	glBufferData(GL_ELEMENT_ARRAY_BUFFER, n * (int)sizeof *indexes, indexes, GL_STATIC_DRAW);
	glDrawElements(mode, n, GL_UNSIGNED_SHORT, (void *)0);
}

/*
 * The lines scene. Each vertex is at the center of a pixel.
 * Row 0: GL_LINES that are horizontal, vertical, and diagonal, then one line of two colors.
 * Row 1: GL_LINE_STRIP and GL_LINE_LOOP, then GL_LINES and GL_LINE_STRIP with indexes.
 * Row 2: GL_POINTS without and with indexes, then GL_LINES and GL_POINTS with both faces culled.
 * Row 3: GL_TRIANGLE_STRIP and GL_TRIANGLE_FAN.
 */
static void draw_lines(void) {
	static const char *const names[] = {"a", "c"};
	static const struct line_vertex horizontal[] = {
		AT(1, 2, 1, 0, 0), AT(13, 2, 1, 0, 0), AT(13, 6, 0, 1, 0), AT(1, 6, 0, 1, 0),
	};
	static const struct line_vertex vertical[] = {
		AT(18, 1, 0, 0, 1), AT(18, 13, 0, 0, 1), AT(22, 13, 1, 1, 0), AT(22, 1, 1, 1, 0),
	};
	static const struct line_vertex diagonal[] = {
		AT(33, 1, 0, 1, 1), AT(45, 13, 0, 1, 1), AT(46, 2, 1, 0, 1), AT(38, 10, 1, 0, 1),
	};
	static const struct line_vertex colors[] = {AT(50, 6, 1, 0, 0), AT(62, 6, 0, 0, 1)};
	static const struct line_vertex strip[] = {
		AT(2, 18, 1, 0, 0), AT(14, 18, 1, 0, 0), AT(14, 30, 1, 0, 0), AT(2, 30, 1, 0, 0),
	};
	static const struct line_vertex loop[] = {
		AT(18, 18, 0, 1, 0), AT(30, 18, 0, 1, 0), AT(30, 30, 0, 1, 0), AT(18, 30, 0, 1, 0),
	};
	static const struct line_vertex indexed[] = {
		AT(34, 18, 0, 0, 1), AT(46, 18, 0, 0, 1), AT(34, 26, 0, 0, 1), AT(46, 26, 0, 0, 1),
	};
	static const struct line_vertex indexed_strip[] = {
		AT(50, 18, 1, 1, 0), AT(62, 18, 1, 1, 0), AT(62, 30, 1, 1, 0),
	};
	static const struct line_vertex points[] = {
		AT(2, 34, 1, 0, 0), AT(6, 38, 0, 1, 0), AT(10, 42, 0, 0, 1), AT(14, 46, 1, 1, 1),
	};
	static const struct line_vertex indexed_points[] = {
		AT(18, 34, 1, 0, 0), AT(22, 38, 0, 1, 0), AT(26, 42, 0, 0, 1),
	};
	static const struct line_vertex culled_line[] = {AT(34, 38, 1, 0, 1), AT(46, 38, 1, 0, 1)};
	static const struct line_vertex culled_point[] = {AT(54, 38, 0, 1, 1)};
	static const struct line_vertex triangle_strip[] = {
		{0, 48, 1, 0, 0}, {16, 48, 1, 0, 0}, {0, 64, 1, 0, 0}, {16, 64, 1, 0, 0},
	};
	static const struct line_vertex triangle_fan[] = {
		{16, 48, 0, 1, 0}, {32, 48, 0, 1, 0}, {32, 64, 0, 1, 0}, {16, 64, 0, 1, 0},
	};
	static const unsigned short line_indexes[] = {2, 3};
	static const unsigned short strip_indexes[] = {2, 1, 0};
	static const unsigned short point_indexes[] = {2, 0};

	link_program(line_vertex_src, color_fragment_src, names, 2);
	draw_mode(GL_LINES, horizontal, sizeof horizontal, NULL, 4);
	draw_mode(GL_LINES, vertical, sizeof vertical, NULL, 4);
	draw_mode(GL_LINES, diagonal, sizeof diagonal, NULL, 4);
	draw_mode(GL_LINES, colors, sizeof colors, NULL, 2);
	gl_check("lines row 0");

	draw_mode(GL_LINE_STRIP, strip, sizeof strip, NULL, 4);
	draw_mode(GL_LINE_LOOP, loop, sizeof loop, NULL, 4);
	draw_mode(GL_LINES, indexed, sizeof indexed, line_indexes, 2);
	draw_mode(GL_LINE_STRIP, indexed_strip, sizeof indexed_strip, strip_indexes, 3);
	gl_check("lines row 1");

	draw_mode(GL_POINTS, points, sizeof points, NULL, 4);
	draw_mode(GL_POINTS, indexed_points, sizeof indexed_points, point_indexes, 2);
	glEnable(GL_CULL_FACE);
	glCullFace(GL_FRONT_AND_BACK);
	draw_mode(GL_LINES, culled_line, sizeof culled_line, NULL, 2);
	draw_mode(GL_POINTS, culled_point, sizeof culled_point, NULL, 1);
	glDisable(GL_CULL_FACE);
	gl_check("lines row 2");

	draw_mode(GL_TRIANGLE_STRIP, triangle_strip, sizeof triangle_strip, NULL, 4);
	draw_mode(GL_TRIANGLE_FAN, triangle_fan, sizeof triangle_fan, NULL, 4);
	gl_check("lines row 3");
}

/*
 * The pointcoord scene. The fragment shader writes gl_PointCoord to the color. Row 0 holds a green point
 * without gl_PointCoord, and row 1 holds two points with it. Row 2 holds a line that uses the same program
 * as row 1.
 */
static void draw_pointcoord(void) {
	static const char *const names[] = {"a", "c"};
	static const char coord_fragment_src[] =
		"precision mediump float;\n"
		"varying vec4 v;\n"
		"void main() {\n"
		"  gl_FragColor = vec4(gl_PointCoord, v.b, 1.0);\n"
		"}\n";
	static const struct line_vertex plain[] = {AT(2, 2, 0, 1, 0)};
	static const struct line_vertex coords[] = {AT(2, 18, 0, 0, 1), AT(6, 22, 0, 0, 0)};
	static const struct line_vertex line[] = {AT(2, 34, 0, 0, 1), AT(14, 34, 0, 0, 1)};

	link_program(line_vertex_src, color_fragment_src, names, 2);
	draw_mode(GL_POINTS, plain, sizeof plain, NULL, 1);
	gl_check("pointcoord row 0");
	link_program(line_vertex_src, coord_fragment_src, names, 2);
	draw_mode(GL_POINTS, coords, sizeof coords, NULL, 2);
	gl_check("pointcoord row 1");
	draw_mode(GL_LINES, line, sizeof line, NULL, 2);
	gl_check("pointcoord row 2");
}

/* A vertex scene: its argument and its draw function. Each vertex scene prints every fourth pixel. */
struct vertex_scene {
	const char *name;
	void (*draw)(void);
};

static const struct vertex_scene vertex_scenes[] = {
	{"vformats", draw_vformats},
	{"constattr", draw_constattr},
	{"ushort2", draw_ushort2},
	{"instanced", draw_instanced},
	{"lines", draw_lines},
	{"pointcoord", draw_pointcoord},
};

/* Return the vertex scene of the argument, or NULL. */
static const struct vertex_scene *find_vertex_scene(const char *name) {
	size_t i;
	for (i = 0; i < sizeof vertex_scenes / sizeof vertex_scenes[0]; i++) {
		if (strcmp(vertex_scenes[i].name, name) == 0) {
			return &vertex_scenes[i];
		}
	}
	return NULL;
}

/* Print each name of GL_EXTENSIONS on its own line. */
static void print_extensions(void) {
	const char *ext = (const char *)glGetString(GL_EXTENSIONS);
	const char *p;
	size_t n;
	gl_check("glGetString(GL_EXTENSIONS)");
	if (ext == NULL) {
		fprintf(stderr, "glGetString(GL_EXTENSIONS): NULL\n");
		exit(1);
	}
	for (p = ext; *p != '\0'; p += n) {
		while (*p == ' ') {
			p++;
		}
		n = strcspn(p, " ");
		if (n > 0) {
			printf("extension %.*s\n", (int)n, p);
		}
	}
}

/*
 * Print the largest size of each texture target and the largest numbers of varyings and uniforms. Then ask
 * for a cube map and for a 3D texture that are larger than the size 1, and print the GL error of each request.
 */
static void print_limits(void) {
	static const struct {
		const char *name;
		GLenum pname;
	} limits[] = {
		{"GL_MAX_TEXTURE_SIZE", GL_MAX_TEXTURE_SIZE},
		{"GL_MAX_CUBE_MAP_TEXTURE_SIZE", GL_MAX_CUBE_MAP_TEXTURE_SIZE},
		{"GL_MAX_3D_TEXTURE_SIZE_OES", GL_MAX_3D_TEXTURE_SIZE_OES},
		{"GL_MAX_VARYING_VECTORS", GL_MAX_VARYING_VECTORS},
		{"GL_MAX_VERTEX_UNIFORM_VECTORS", GL_MAX_VERTEX_UNIFORM_VECTORS},
	};
	PFNGLTEXIMAGE3DOESPROC tex_image_3d = (PFNGLTEXIMAGE3DOESPROC)eglGetProcAddress("glTexImage3DOES");
	GLuint tex[2];
	size_t i;
	for (i = 0; i < sizeof limits / sizeof limits[0]; i++) {
		GLint value = 0;
		glGetIntegerv(limits[i].pname, &value);
		gl_check(limits[i].name);
		printf("limit %s %d\n", limits[i].name, value);
	}
	if (tex_image_3d == NULL) {
		fprintf(stderr, "eglGetProcAddress(glTexImage3DOES): NULL\n");
		exit(1);
	}
	glGenTextures(2, tex);
	glBindTexture(GL_TEXTURE_CUBE_MAP, tex[0]);
	glTexImage2D(GL_TEXTURE_CUBE_MAP_POSITIVE_X, 0, GL_RGBA, 16, 16, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	printf("cube map 16x16: glError 0x%x\n", glGetError());
	glBindTexture(GL_TEXTURE_3D_OES, tex[1]);
	tex_image_3d(GL_TEXTURE_3D_OES, 0, GL_RGBA, 8, 8, 8, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	printf("3D texture 8x8x8: glError 0x%x\n", glGetError());
	glDeleteTextures(2, tex);
	gl_check("print_limits");
}

/* The configs scene prints each EGL config of the display and the config that eglChooseConfig gives for RGBA 8 and stencil 8. */
static void print_configs(EGLDisplay display) {
	static const EGLint names[9] = {
		EGL_CONFIG_ID, EGL_RED_SIZE, EGL_GREEN_SIZE, EGL_BLUE_SIZE, EGL_ALPHA_SIZE,
		EGL_DEPTH_SIZE, EGL_STENCIL_SIZE, EGL_SURFACE_TYPE, EGL_RENDERABLE_TYPE,
	};
	static const EGLint want[] = {
		EGL_SURFACE_TYPE, EGL_PBUFFER_BIT, EGL_RENDERABLE_TYPE, EGL_OPENGL_ES2_BIT,
		EGL_RED_SIZE, 8, EGL_GREEN_SIZE, 8, EGL_BLUE_SIZE, 8, EGL_ALPHA_SIZE, 8, EGL_STENCIL_SIZE, 8,
		EGL_NONE,
	};
	EGLConfig *list, chosen;
	EGLint n = 0, got = 0, i, k, v[9], id = 0;
	if (!eglGetConfigs(display, NULL, 0, &n)) {
		egl_fail("eglGetConfigs");
	}
	list = calloc((size_t)(n > 0 ? n : 1), sizeof *list);
	if (list == NULL) {
		fprintf(stderr, "calloc: out of memory\n");
		exit(1);
	}
	if (!eglGetConfigs(display, list, n, &n)) {
		egl_fail("eglGetConfigs");
	}
	printf("configs %d\n", n);
	for (i = 0; i < n; i++) {
		for (k = 0; k < 9; k++) {
			if (!eglGetConfigAttrib(display, list[i], names[k], &v[k])) {
				egl_fail("eglGetConfigAttrib");
			}
		}
		printf("config %d: rgba %d %d %d %d, depth %d, stencil %d, surface 0x%x, renderable 0x%x\n",
		       v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[8]);
	}
	free(list);
	if (!eglChooseConfig(display, want, &chosen, 1, &got)) {
		egl_fail("eglChooseConfig");
	}
	if (got > 0 && !eglGetConfigAttrib(display, chosen, EGL_CONFIG_ID, &id)) {
		egl_fail("eglGetConfigAttrib");
	}
	printf("choose rgba 8 8 8 8, stencil 8, pbuffer, OpenGL ES 2: %d configs, first config %d\n", got, id);
}

/*
 * Read the whole target once. Print every fourth pixel, from (2, 2) to (62, 62), then the n pixels of
 * the list extra.
 */
static void print_grid_pixels(const int (*extra)[2], int n) {
	unsigned char p[64 * 64 * 4];
	int x, y, i;
	glReadPixels(0, 0, 64, 64, GL_RGBA, GL_UNSIGNED_BYTE, p);
	gl_check("glReadPixels");
	for (y = 2; y < 64; y += 4) {
		for (x = 2; x < 64; x += 4) {
			const unsigned char *q = p + 4 * (64 * y + x);
			printf("pixel %d %d: %d %d %d %d\n", x, y, q[0], q[1], q[2], q[3]);
		}
	}
	for (i = 0; i < n; i++) {
		const unsigned char *q = p + 4 * (64 * extra[i][1] + extra[i][0]);
		printf("pixel %d %d: %d %d %d %d\n", extra[i][0], extra[i][1], q[0], q[1], q[2], q[3]);
	}
}

/* Print every fourth pixel of the texture scene, from (2, 2) to (62, 62). */
static void print_texture_pixels(void) {
	print_grid_pixels(NULL, 0);
}

/* Print every fourth pixel of the kill scene, and the pixels at the edges of the discard. */
static void print_kill_pixels(void) {
	static const int edges[][2] = {{19, 10}, {20, 10}, {21, 10}, {30, 39}, {30, 40}, {30, 41}, {0, 0}, {63, 0}};
	print_grid_pixels(edges, (int)(sizeof edges / sizeof edges[0]));
}

/*
 * Draw a scene again into a 64 x 64 pbuffer surface, the window system buffer of EGL, and print its
 * pixels. Mesa draws a window system buffer upside down, so this draw has the other viewport sign.
 */
static void pbuffer_scene(EGLDisplay display, EGLConfig config, EGLContext ctx, void (*draw)(void), void (*print)(void)) {
	static const EGLint attribs[] = {EGL_WIDTH, 64, EGL_HEIGHT, 64, EGL_NONE};
	EGLSurface pb = eglCreatePbufferSurface(display, config, attribs);
	if (pb == EGL_NO_SURFACE) {
		egl_fail("eglCreatePbufferSurface");
	}
	if (!eglMakeCurrent(display, pb, pb, ctx)) {
		egl_fail("eglMakeCurrent");
	}
	glBindFramebuffer(GL_FRAMEBUFFER, 0);
	glViewport(0, 0, 64, 64);
	glClearColor(0.0f, 0.0f, 0.0f, 1.0f);
	glClear(GL_COLOR_BUFFER_BIT);
	draw();
	printf("pbuffer\n");
	print();
}

/* A depth or stencil scene: its argument, its draw function, and 1 when it also draws into the pbuffer. */
struct ds_scene {
	const char *name;
	void (*draw)(void);
	int pbuffer;
};

static const struct ds_scene ds_scenes[] = {
	{"stencil", draw_stencil, 1},
	{"depth", draw_depth, 1},
	{"dsclear", draw_dsclear, 1},
	{"dsafields", draw_dsafields, 1},
	{"stencilref", draw_stencilref, 1},
	{"stencilref2", draw_stencilref2, 0},
	{"depthtex", draw_depthtex, 1},
	{"offset", draw_offset, 1},
	{"offset2", draw_offset2, 0},
};

/* Return the depth or stencil scene of the argument, or NULL. */
static const struct ds_scene *find_ds_scene(const char *name) {
	size_t i;
	for (i = 0; i < sizeof ds_scenes / sizeof ds_scenes[0]; i++) {
		if (strcmp(ds_scenes[i].name, name) == 0) {
			return &ds_scenes[i];
		}
	}
	return NULL;
}

int main(int argc, char **argv) {
	int configs_only = 0;
	const struct ds_scene *ds = NULL;
	const struct copy_scene *copy = NULL;
	const struct vertex_scene *vertex = NULL;
	int clear_only = 0;
	int scene_only = 0;
	int texture_only = 0;
	int arith_only = 0;
	int integer_only = 0;
	int kill_only = 0;
	int branch_only = 0;
	int loop_only = 0;
	int deriv_only = 0;
	PFNEGLGETPLATFORMDISPLAYEXTPROC get_display;
	EGLDisplay display;
	EGLConfig config;
	EGLint config_count = 0;
	EGLContext ctx;
	const GLubyte *renderer;
	const GLubyte *version;
	GLuint tex, fb;

	static const EGLint config_attribs[] = {
		EGL_SURFACE_TYPE, EGL_PBUFFER_BIT,
		EGL_RENDERABLE_TYPE, EGL_OPENGL_ES2_BIT,
		EGL_RED_SIZE, 8, EGL_GREEN_SIZE, 8, EGL_BLUE_SIZE, 8,
		EGL_NONE
	};
	/* The depth and stencil scenes draw into a pbuffer with depth 24 and stencil 8. */
	static const EGLint ds_config_attribs[] = {
		EGL_SURFACE_TYPE, EGL_PBUFFER_BIT,
		EGL_RENDERABLE_TYPE, EGL_OPENGL_ES2_BIT,
		EGL_RED_SIZE, 8, EGL_GREEN_SIZE, 8, EGL_BLUE_SIZE, 8,
		EGL_DEPTH_SIZE, 24, EGL_STENCIL_SIZE, 8,
		EGL_NONE
	};
	/* The copy scenes copy RGBA from a pbuffer, so the pbuffer needs alpha. */
	static const EGLint copy_config_attribs[] = {
		EGL_SURFACE_TYPE, EGL_PBUFFER_BIT,
		EGL_RENDERABLE_TYPE, EGL_OPENGL_ES2_BIT,
		EGL_RED_SIZE, 8, EGL_GREEN_SIZE, 8, EGL_BLUE_SIZE, 8, EGL_ALPHA_SIZE, 8,
		EGL_NONE
	};
	static const EGLint context_attribs[] = {EGL_CONTEXT_CLIENT_VERSION, 2, EGL_NONE};
	const EGLint *attribs = config_attribs;

	if (argc == 2 && strcmp(argv[1], "configs") == 0) {
		configs_only = 1;
	} else if (argc == 2 && (ds = find_ds_scene(argv[1])) != NULL) {
		/* ds names the scene. */
		attribs = ds_config_attribs;
	} else if (argc == 2 && (copy = find_copy_scene(argv[1])) != NULL) {
		/* copy names the scene. */
		attribs = copy_config_attribs;
	} else if (argc == 2 && (vertex = find_vertex_scene(argv[1])) != NULL) {
		/* vertex names the scene. */
	} else if (argc == 2 && strcmp(argv[1], "clear") == 0) {
		clear_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "scene") == 0) {
		scene_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "texture") == 0) {
		texture_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "arith") == 0) {
		arith_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "integer") == 0) {
		integer_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "kill") == 0) {
		kill_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "branch") == 0) {
		branch_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "loop") == 0) {
		loop_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "deriv") == 0) {
		deriv_only = 1;
	} else if (argc != 1) {
		fprintf(stderr, "usage: triangle [clear|scene|texture|arith|integer|kill|branch|loop|deriv|configs|"
		                "stencil|depth|dsclear|dsafields|stencilref|stencilref2|depthtex|offset|offset2|"
		                "copysub|copyimg|copyrgb|copypb|mipmap|vformats|constattr|ushort2|instanced|lines|pointcoord]\n");
		return 1;
	}

	get_display = (PFNEGLGETPLATFORMDISPLAYEXTPROC)eglGetProcAddress("eglGetPlatformDisplayEXT");
	if (get_display == NULL) {
		fprintf(stderr, "eglGetProcAddress: eglGetPlatformDisplayEXT is missing\n");
		return 1;
	}
	display = get_display(EGL_PLATFORM_SURFACELESS_MESA, EGL_DEFAULT_DISPLAY, NULL);
	if (display == EGL_NO_DISPLAY) {
		egl_fail("eglGetPlatformDisplayEXT");
	}
	if (!eglInitialize(display, NULL, NULL)) {
		egl_fail("eglInitialize");
	}
	if (!eglBindAPI(EGL_OPENGL_ES_API)) {
		egl_fail("eglBindAPI");
	}
	if (configs_only) {
		print_configs(display);
	}
	if (!eglChooseConfig(display, attribs, &config, 1, &config_count)) {
		egl_fail("eglChooseConfig");
	}
	if (config_count < 1) {
		fprintf(stderr, "eglChooseConfig: no config\n");
		return 1;
	}
	ctx = eglCreateContext(display, config, EGL_NO_CONTEXT, context_attribs);
	if (ctx == EGL_NO_CONTEXT) {
		egl_fail("eglCreateContext");
	}
	if (!eglMakeCurrent(display, EGL_NO_SURFACE, EGL_NO_SURFACE, ctx)) {
		egl_fail("eglMakeCurrent");
	}
	copy_display = display;
	copy_config = config;
	copy_ctx = ctx;

	renderer = glGetString(GL_RENDERER);
	version = glGetString(GL_VERSION);
	gl_check("glGetString");
	if (renderer == NULL || version == NULL) {
		fprintf(stderr, "glGetString: NULL\n");
		return 1;
	}
	printf("GL_RENDERER: %s\n", renderer);
	printf("GL_VERSION: %s\n", version);
	if (configs_only) {
		print_extensions();
		print_limits();
		printf("glError 0\n");
		return 0;
	}

	glGenTextures(1, &tex);
	glBindTexture(GL_TEXTURE_2D, tex);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA, 64, 64, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glGenFramebuffers(1, &fb);
	glBindFramebuffer(GL_FRAMEBUFFER, fb);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, tex, 0);
	gl_check("framebuffer setup");
	if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
		fprintf(stderr, "framebuffer is not complete\n");
		return 1;
	}

	glViewport(0, 0, 64, 64);
	if (scene_only || texture_only || arith_only || integer_only || kill_only || branch_only || loop_only || deriv_only ||
	    ds != NULL || copy != NULL || vertex != NULL) {
		glClearColor(0.0f, 0.0f, 0.0f, 1.0f);
	} else {
		glClearColor(0.2f, 0.4f, 0.6f, 1.0f);
	}
	glClear(GL_COLOR_BUFFER_BIT);
	gl_check("clear");

	if (scene_only) {
		draw_scene();
	} else if (texture_only) {
		draw_textures();
	} else if (arith_only) {
		draw_arith();
	} else if (integer_only) {
		draw_integer();
	} else if (kill_only) {
		draw_kill();
	} else if (branch_only) {
		draw_branch();
	} else if (loop_only) {
		draw_loop();
	} else if (deriv_only) {
		draw_deriv();
	} else if (ds != NULL) {
		ds->draw();
	} else if (copy != NULL) {
		copy->draw();
	} else if (vertex != NULL) {
		vertex->draw();
	} else if (!clear_only) {
		draw_triangle();
	}

	if (scene_only) {
		print_scene_pixels();
	} else if (texture_only || arith_only || integer_only || branch_only || loop_only) {
		print_texture_pixels();
	} else if (kill_only) {
		print_kill_pixels();
		pbuffer_scene(display, config, ctx, draw_kill, print_kill_pixels);
	} else if (deriv_only) {
		print_texture_pixels();
		pbuffer_scene(display, config, ctx, draw_deriv, print_texture_pixels);
	} else if (ds != NULL) {
		print_texture_pixels();
		if (ds->pbuffer) {
			on_pbuffer = 1;
			pbuffer_scene(display, config, ctx, ds->draw, print_texture_pixels);
		}
	} else if (copy != NULL) {
		copy->print();
	} else if (vertex != NULL) {
		print_grid_pixels(NULL, 0);
	} else {
		print_pixel(2, 2);
		print_pixel(32, 20);
		print_pixel(16, 12);
		print_pixel(48, 12);
		print_pixel(32, 44);
	}
	gl_check("final");
	printf("glError 0\n");
	return 0;
}
