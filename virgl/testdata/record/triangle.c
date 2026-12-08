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

/*
 * Draw one triangle on a 64 x 64 texture with EGL surfaceless and OpenGL ES 2.
 * Usage: triangle [clear|scene|texture]. The argument clear skips the triangle. The argument scene
 * draws the scene of draw_scene and prints its pixels. The argument texture draws the scene of
 * draw_textures and prints every fourth pixel.
 * The program prints the renderer, the version, and five pixels.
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

/* Draw cell (c, r) with the texture coordinates t0 to t1 in both directions. */
static void draw_cell(int c, int r, float t0, float t1) {
	float x0 = -1.0f + 0.5f * (float)c, y0 = -1.0f + 0.5f * (float)r;
	float x1 = x0 + 0.5f, y1 = y0 + 0.5f;
	float v[] = {
		x0, y0, t0, t0, x1, y0, t1, t0, x1, y1, t1, t1,
		x0, y0, t0, t0, x1, y1, t1, t1, x0, y1, t0, t1,
	};
	glBufferData(GL_ARRAY_BUFFER, sizeof v, v, GL_STREAM_DRAW);
	glDrawArrays(GL_TRIANGLES, 0, 6);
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

/* Print every fourth pixel of the texture scene, from (2, 2) to (62, 62). */
static void print_texture_pixels(void) {
	unsigned char p[64 * 64 * 4];
	int x, y;
	glReadPixels(0, 0, 64, 64, GL_RGBA, GL_UNSIGNED_BYTE, p);
	gl_check("glReadPixels");
	for (y = 2; y < 64; y += 4) {
		for (x = 2; x < 64; x += 4) {
			const unsigned char *q = p + 4 * (64 * y + x);
			printf("pixel %d %d: %d %d %d %d\n", x, y, q[0], q[1], q[2], q[3]);
		}
	}
}

int main(int argc, char **argv) {
	int clear_only = 0;
	int scene_only = 0;
	int texture_only = 0;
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
		EGL_NONE
	};
	static const EGLint context_attribs[] = {EGL_CONTEXT_CLIENT_VERSION, 2, EGL_NONE};

	if (argc == 2 && strcmp(argv[1], "clear") == 0) {
		clear_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "scene") == 0) {
		scene_only = 1;
	} else if (argc == 2 && strcmp(argv[1], "texture") == 0) {
		texture_only = 1;
	} else if (argc != 1) {
		fprintf(stderr, "usage: triangle [clear|scene|texture]\n");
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
	if (!eglChooseConfig(display, config_attribs, &config, 1, &config_count)) {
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

	renderer = glGetString(GL_RENDERER);
	version = glGetString(GL_VERSION);
	gl_check("glGetString");
	if (renderer == NULL || version == NULL) {
		fprintf(stderr, "glGetString: NULL\n");
		return 1;
	}
	printf("GL_RENDERER: %s\n", renderer);
	printf("GL_VERSION: %s\n", version);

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
	if (scene_only || texture_only) {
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
	} else if (!clear_only) {
		draw_triangle();
	}

	if (scene_only) {
		print_scene_pixels();
	} else if (texture_only) {
		print_texture_pixels();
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
