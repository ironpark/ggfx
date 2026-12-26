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
 * Probe the words of sampler views, sampler states, and their bind commands.
 * The program draws one quad for each step. Each step changes one GL value from the base state.
 * A clear with the red value step/256 starts each step, so a reader of the stream finds the step.
 * The program uses a desktop OpenGL context with EGL surfaceless.
 * It prints the renderer, the version, one line for each step, and one pixel.
 * It exits with 1 on an EGL error, a GL error, a shader error, or a missing extension.
 */

#define GL_GLEXT_PROTOTYPES 1
#include <EGL/egl.h>
#include <EGL/eglext.h>
#include <GL/gl.h>
#include <GL/glext.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int step_number;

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
		fprintf(stderr, "shader: %s\n%s\n", log, src);
		exit(1);
	}
	return s;
}

static GLuint link_program(const char *vs, const char *fs) {
	GLuint prog = glCreateProgram();
	GLint linked = GL_FALSE;
	glAttachShader(prog, compile(GL_VERTEX_SHADER, vs));
	glAttachShader(prog, compile(GL_FRAGMENT_SHADER, fs));
	glBindAttribLocation(prog, 0, "a");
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

static const char vs_plain[] =
	"#version 130\n"
	"in vec2 a;\n"
	"out vec2 uv;\n"
	"void main() {\n"
	"  uv = a * 0.5 + 0.5;\n"
	"  gl_Position = vec4(a, 0.0, 1.0);\n"
	"}\n";

static const char fs_2d[] =
	"#version 130\n"
	"uniform sampler2D s;\n"
	"in vec2 uv;\n"
	"void main() {\n"
	"  gl_FragColor = texture(s, uv);\n"
	"}\n";

static const char fs_two[] =
	"#version 130\n"
	"uniform sampler2D s;\n"
	"uniform sampler2D s1;\n"
	"in vec2 uv;\n"
	"void main() {\n"
	"  gl_FragColor = texture(s, uv) + texture(s1, uv);\n"
	"}\n";

static const char fs_array[] =
	"#version 130\n"
	"uniform sampler2DArray s;\n"
	"in vec2 uv;\n"
	"void main() {\n"
	"  gl_FragColor = texture(s, vec3(uv, 0.0));\n"
	"}\n";

static const char fs_shadow[] =
	"#version 130\n"
	"uniform sampler2DShadow s;\n"
	"in vec2 uv;\n"
	"void main() {\n"
	"  gl_FragColor = vec4(texture(s, vec3(uv, 0.5)));\n"
	"}\n";

static const char vs_fetch[] =
	"#version 130\n"
	"uniform sampler2D s;\n"
	"in vec2 a;\n"
	"out vec4 c;\n"
	"void main() {\n"
	"  c = textureLod(s, a * 0.5 + 0.5, 0.0);\n"
	"  gl_Position = vec4(a, 0.0, 1.0);\n"
	"}\n";

static const char vs_tex[] =
	"#version 130\n"
	"uniform sampler2D s;\n"
	"in vec2 a;\n"
	"out vec4 c;\n"
	"void main() {\n"
	"  c = texture(s, a * 0.5 + 0.5);\n"
	"  gl_Position = vec4(a, 0.0, 1.0);\n"
	"}\n";

static const char fs_color[] =
	"#version 130\n"
	"in vec4 c;\n"
	"void main() {\n"
	"  gl_FragColor = c;\n"
	"}\n";

static const float quad[] = {
	-1.0f, -1.0f, 1.0f, -1.0f, 1.0f, 1.0f,
	-1.0f, -1.0f, 1.0f, 1.0f, -1.0f, 1.0f,
};

static GLuint prog_2d, prog_two, prog_array, prog_shadow, prog_fetch, prog_vtex;

/* Start a step: a clear with the red value step/256, then the name on stdout. */
static void begin(const char *name) {
	glClearColor((float)step_number / 256.0f, 0.0f, 0.0f, 1.0f);
	glClear(GL_COLOR_BUFFER_BIT);
	printf("step %d: %s\n", step_number, name);
	step_number++;
}

/* Draw the quad with prog, which reads unit 0 through the uniform s. */
static void draw(GLuint prog) {
	glUseProgram(prog);
	glDrawArrays(GL_TRIANGLES, 0, 6);
	gl_check("draw");
}

/* A 4x4 RGBA texture with three levels of distinct texels. */
static GLuint rgba_texture(void) {
	GLuint tex;
	unsigned char texels[4 * 4 * 4];
	int i, level;
	for (i = 0; i < (int)sizeof texels; i++) {
		texels[i] = (unsigned char)(i * 13 + 7);
	}
	glGenTextures(1, &tex);
	glBindTexture(GL_TEXTURE_2D, tex);
	glTexStorage2D(GL_TEXTURE_2D, 3, GL_RGBA8, 4, 4);
	for (level = 0; level < 3; level++) {
		int side = 4 >> level;
		glTexSubImage2D(GL_TEXTURE_2D, level, 0, 0, side, side, GL_RGBA, GL_UNSIGNED_BYTE, texels);
	}
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	gl_check("rgba texture");
	return tex;
}

/* A 4x4 RGBA16F texture with three levels. */
static GLuint half_texture(void) {
	GLuint tex;
	unsigned short texels[4 * 4 * 4];
	int i, level;
	for (i = 0; i < 4 * 4 * 4; i++) {
		texels[i] = (unsigned short)(0x3400 + 0x40 * (i % 16)); /* 0.25 and up */
	}
	glGenTextures(1, &tex);
	glBindTexture(GL_TEXTURE_2D, tex);
	glTexStorage2D(GL_TEXTURE_2D, 3, GL_RGBA16F, 4, 4);
	for (level = 0; level < 3; level++) {
		int side = 4 >> level;
		glTexSubImage2D(GL_TEXTURE_2D, level, 0, 0, side, side, GL_RGBA, GL_HALF_FLOAT, texels);
	}
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	gl_check("half texture");
	return tex;
}

/* A 4x4 R8 texture with one level. */
static GLuint r8_texture(void) {
	GLuint tex;
	unsigned char texels[4 * 4];
	int i;
	for (i = 0; i < 16; i++) {
		texels[i] = (unsigned char)(i * 16 + 8);
	}
	glGenTextures(1, &tex);
	glBindTexture(GL_TEXTURE_2D, tex);
	glPixelStorei(GL_UNPACK_ALIGNMENT, 1);
	glTexStorage2D(GL_TEXTURE_2D, 1, GL_R8, 4, 4);
	glTexSubImage2D(GL_TEXTURE_2D, 0, 0, 0, 4, 4, GL_RED, GL_UNSIGNED_BYTE, texels);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	gl_check("r8 texture");
	return tex;
}

/* Set one integer parameter of the 2D texture tex, draw, and set the value back. */
static void step_param(const char *name, GLuint tex, GLenum pname, GLint value, GLint base) {
	begin(name);
	glBindTexture(GL_TEXTURE_2D, tex);
	glTexParameteri(GL_TEXTURE_2D, pname, value);
	draw(prog_2d);
	glTexParameteri(GL_TEXTURE_2D, pname, base);
}

/* Set one float parameter of the 2D texture tex, draw, and set the value back. */
static void step_paramf(const char *name, GLuint tex, GLenum pname, GLfloat value, GLfloat base) {
	begin(name);
	glBindTexture(GL_TEXTURE_2D, tex);
	glTexParameterf(GL_TEXTURE_2D, pname, value);
	draw(prog_2d);
	glTexParameterf(GL_TEXTURE_2D, pname, base);
}

static int has_extension(const char *name) {
	GLint n = 0, i;
	glGetIntegerv(GL_NUM_EXTENSIONS, &n);
	for (i = 0; i < n; i++) {
		if (strcmp((const char *)glGetStringi(GL_EXTENSIONS, i), name) == 0) {
			return 1;
		}
	}
	return 0;
}

static void require(const char *name) {
	if (!has_extension(name)) {
		fprintf(stderr, "missing extension %s\n", name);
		exit(1);
	}
}

static void run_steps(void) {
	GLuint a = rgba_texture();
	GLuint b = rgba_texture();
	GLuint h = half_texture();
	GLuint view_srgb, view_array, layers, view_layers, depth;
	unsigned char layer_texels[4 * 4 * 4 * 4];
	unsigned int depth_texels[4 * 4];
	static const GLfloat border[4] = {0.25f, 0.5f, 0.75f, 1.0f};
	static const GLfloat no_border[4] = {0.0f, 0.0f, 0.0f, 0.0f};
	int i;

	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, a);

	begin("base");
	draw(prog_2d);

	step_param("wrap s clamp to edge", a, GL_TEXTURE_WRAP_S, GL_CLAMP_TO_EDGE, GL_REPEAT);
	step_param("wrap t clamp to edge", a, GL_TEXTURE_WRAP_T, GL_CLAMP_TO_EDGE, GL_REPEAT);
	step_param("wrap r clamp to edge", a, GL_TEXTURE_WRAP_R, GL_CLAMP_TO_EDGE, GL_REPEAT);
	step_param("wrap s mirrored repeat", a, GL_TEXTURE_WRAP_S, GL_MIRRORED_REPEAT, GL_REPEAT);
	step_param("wrap s clamp to border", a, GL_TEXTURE_WRAP_S, GL_CLAMP_TO_BORDER, GL_REPEAT);
	step_param("mag filter linear", a, GL_TEXTURE_MAG_FILTER, GL_LINEAR, GL_NEAREST);
	step_param("min filter linear", a, GL_TEXTURE_MIN_FILTER, GL_LINEAR, GL_NEAREST);
	step_param("min filter nearest mipmap nearest", a, GL_TEXTURE_MIN_FILTER, GL_NEAREST_MIPMAP_NEAREST, GL_NEAREST);
	step_param("min filter nearest mipmap linear", a, GL_TEXTURE_MIN_FILTER, GL_NEAREST_MIPMAP_LINEAR, GL_NEAREST);
	step_paramf("lod bias 1.5", a, GL_TEXTURE_LOD_BIAS, 1.5f, 0.0f);
	step_paramf("min lod 0.5", a, GL_TEXTURE_MIN_LOD, 0.5f, -1000.0f);
	step_paramf("max lod 2.5", a, GL_TEXTURE_MAX_LOD, 2.5f, 1000.0f);

	begin("wrap s clamp to border with a border color");
	glBindTexture(GL_TEXTURE_2D, a);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_WRAP_S, GL_CLAMP_TO_BORDER);
	glTexParameterfv(GL_TEXTURE_2D, GL_TEXTURE_BORDER_COLOR, border);
	draw(prog_2d);
	glTexParameterfv(GL_TEXTURE_2D, GL_TEXTURE_BORDER_COLOR, no_border);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_WRAP_S, GL_REPEAT);

	step_param("swizzle r green", a, GL_TEXTURE_SWIZZLE_R, GL_GREEN, GL_RED);
	step_param("swizzle g blue", a, GL_TEXTURE_SWIZZLE_G, GL_BLUE, GL_GREEN);
	step_param("swizzle b alpha", a, GL_TEXTURE_SWIZZLE_B, GL_ALPHA, GL_BLUE);
	step_param("swizzle a red", a, GL_TEXTURE_SWIZZLE_A, GL_RED, GL_ALPHA);
	step_param("swizzle r zero", a, GL_TEXTURE_SWIZZLE_R, GL_ZERO, GL_RED);
	step_param("swizzle r one", a, GL_TEXTURE_SWIZZLE_R, GL_ONE, GL_RED);
	step_param("base level 1", a, GL_TEXTURE_BASE_LEVEL, 1, 0);
	step_param("max level 1", a, GL_TEXTURE_MAX_LEVEL, 1, 1000);

	begin("another rgba texture");
	glBindTexture(GL_TEXTURE_2D, b);
	draw(prog_2d);

	begin("rgba16f texture");
	glBindTexture(GL_TEXTURE_2D, h);
	draw(prog_2d);

	/* A view of a with another format: only the format of the sampler view changes. */
	glGenTextures(1, &view_srgb);
	glTextureView(view_srgb, GL_TEXTURE_2D, a, GL_SRGB8_ALPHA8, 0, 3, 0, 1);
	glBindTexture(GL_TEXTURE_2D, view_srgb);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	gl_check("srgb view");
	begin("view of a with the format srgb8 alpha8");
	draw(prog_2d);

	/* A view of a with the target 2D array: only the target of the sampler view changes. */
	glGenTextures(1, &view_array);
	glTextureView(view_array, GL_TEXTURE_2D_ARRAY, a, GL_RGBA8, 0, 3, 0, 1);
	glBindTexture(GL_TEXTURE_2D_ARRAY, view_array);
	glTexParameteri(GL_TEXTURE_2D_ARRAY, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D_ARRAY, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	gl_check("array view");
	begin("view of a with the target 2d array");
	draw(prog_array);

	/* A 2D array texture of four layers, then a view of its layers 1 and 2. */
	for (i = 0; i < (int)sizeof layer_texels; i++) {
		layer_texels[i] = (unsigned char)(i * 5 + 3);
	}
	glGenTextures(1, &layers);
	glBindTexture(GL_TEXTURE_2D_ARRAY, layers);
	glTexStorage3D(GL_TEXTURE_2D_ARRAY, 1, GL_RGBA8, 4, 4, 4);
	glTexSubImage3D(GL_TEXTURE_2D_ARRAY, 0, 0, 0, 0, 4, 4, 4, GL_RGBA, GL_UNSIGNED_BYTE, layer_texels);
	glTexParameteri(GL_TEXTURE_2D_ARRAY, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D_ARRAY, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D_ARRAY, GL_TEXTURE_MAX_LEVEL, 0);
	gl_check("array texture");
	begin("2d array texture of four layers");
	draw(prog_array);

	glGenTextures(1, &view_layers);
	glTextureView(view_layers, GL_TEXTURE_2D_ARRAY, layers, GL_RGBA8, 0, 1, 1, 2);
	glBindTexture(GL_TEXTURE_2D_ARRAY, view_layers);
	glTexParameteri(GL_TEXTURE_2D_ARRAY, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D_ARRAY, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	gl_check("layer view");
	begin("view of layers 1 and 2");
	draw(prog_array);

	/* A depth texture without and with the compare mode, then with another compare function. */
	for (i = 0; i < 16; i++) {
		depth_texels[i] = (unsigned int)i * 0x10000000u;
	}
	glGenTextures(1, &depth);
	glBindTexture(GL_TEXTURE_2D, depth);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_DEPTH_COMPONENT24, 4, 4, 0, GL_DEPTH_COMPONENT, GL_UNSIGNED_INT, depth_texels);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAG_FILTER, GL_NEAREST);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MAX_LEVEL, 0);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_COMPARE_FUNC, GL_LEQUAL);
	gl_check("depth texture");
	begin("depth texture without compare");
	draw(prog_2d);
	begin("depth texture compare lequal");
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_COMPARE_MODE, GL_COMPARE_REF_TO_TEXTURE);
	draw(prog_shadow);
	begin("depth texture compare greater");
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_COMPARE_FUNC, GL_GREATER);
	draw(prog_shadow);

	/* The vertex stage reads a. */
	glBindTexture(GL_TEXTURE_2D, a);
	begin("vertex stage");
	draw(prog_fetch);

	/* Unit 1 holds a, and unit 0 holds nothing. */
	glBindTexture(GL_TEXTURE_2D, 0);
	glActiveTexture(GL_TEXTURE1);
	glBindTexture(GL_TEXTURE_2D, a);
	glUseProgram(prog_2d);
	glUniform1i(glGetUniformLocation(prog_2d, "s"), 1);
	begin("unit 1");
	draw(prog_2d);
	glUniform1i(glGetUniformLocation(prog_2d, "s"), 0);

	/* Unit 0 holds b, and unit 1 holds a. */
	glActiveTexture(GL_TEXTURE0);
	glBindTexture(GL_TEXTURE_2D, b);
	glUseProgram(prog_two);
	glUniform1i(glGetUniformLocation(prog_two, "s"), 0);
	glUniform1i(glGetUniformLocation(prog_two, "s1"), 1);
	begin("units 0 and 1");
	draw(prog_two);

	/* After two units, a program that reads only unit 0. */
	begin("unit 0 after units 0 and 1");
	draw(prog_2d);

	/* The vertex stage reads a with texture() and no level. */
	glBindTexture(GL_TEXTURE_2D, a);
	begin("vertex stage without a level");
	draw(prog_vtex);

	/* An R8 texture of one level on unit 0. */
	glBindTexture(GL_TEXTURE_2D, r8_texture());
	begin("r8 texture");
	draw(prog_2d);
}

int main(void) {
	EGLDisplay display;
	EGLConfig config;
	EGLint config_count = 0;
	EGLContext ctx;
	GLuint tex, fb, vb;
	unsigned char p[4];

	static const EGLint config_attribs[] = {
		EGL_SURFACE_TYPE, EGL_PBUFFER_BIT,
		EGL_RENDERABLE_TYPE, EGL_OPENGL_BIT,
		EGL_NONE
	};
	PFNEGLGETPLATFORMDISPLAYEXTPROC get_display =
		(PFNEGLGETPLATFORMDISPLAYEXTPROC)eglGetProcAddress("eglGetPlatformDisplayEXT");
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
	if (!eglBindAPI(EGL_OPENGL_API)) {
		egl_fail("eglBindAPI");
	}
	if (!eglChooseConfig(display, config_attribs, &config, 1, &config_count)) {
		egl_fail("eglChooseConfig");
	}
	if (config_count < 1) {
		fprintf(stderr, "eglChooseConfig: no config\n");
		return 1;
	}
	ctx = eglCreateContext(display, config, EGL_NO_CONTEXT, NULL);
	if (ctx == EGL_NO_CONTEXT) {
		egl_fail("eglCreateContext");
	}
	if (!eglMakeCurrent(display, EGL_NO_SURFACE, EGL_NO_SURFACE, ctx)) {
		egl_fail("eglMakeCurrent");
	}
	printf("GL_RENDERER: %s\n", glGetString(GL_RENDERER));
	printf("GL_VERSION: %s\n", glGetString(GL_VERSION));
	gl_check("glGetString");
	require("GL_ARB_texture_view");
	require("GL_ARB_texture_storage");
	require("GL_ARB_texture_swizzle");

	glGenTextures(1, &tex);
	glBindTexture(GL_TEXTURE_2D, tex);
	glTexImage2D(GL_TEXTURE_2D, 0, GL_RGBA8, 64, 64, 0, GL_RGBA, GL_UNSIGNED_BYTE, NULL);
	glTexParameteri(GL_TEXTURE_2D, GL_TEXTURE_MIN_FILTER, GL_NEAREST);
	glGenFramebuffers(1, &fb);
	glBindFramebuffer(GL_FRAMEBUFFER, fb);
	glFramebufferTexture2D(GL_FRAMEBUFFER, GL_COLOR_ATTACHMENT0, GL_TEXTURE_2D, tex, 0);
	if (glCheckFramebufferStatus(GL_FRAMEBUFFER) != GL_FRAMEBUFFER_COMPLETE) {
		fprintf(stderr, "framebuffer is not complete\n");
		return 1;
	}
	glBindTexture(GL_TEXTURE_2D, 0);
	glViewport(0, 0, 64, 64);

	prog_2d = link_program(vs_plain, fs_2d);
	prog_two = link_program(vs_plain, fs_two);
	prog_array = link_program(vs_plain, fs_array);
	prog_shadow = link_program(vs_plain, fs_shadow);
	prog_fetch = link_program(vs_fetch, fs_color);
	prog_vtex = link_program(vs_tex, fs_color);

	glGenBuffers(1, &vb);
	glBindBuffer(GL_ARRAY_BUFFER, vb);
	glBufferData(GL_ARRAY_BUFFER, sizeof quad, quad, GL_STATIC_DRAW);
	glVertexAttribPointer(0, 2, GL_FLOAT, GL_FALSE, 2 * sizeof(float), (void *)0);
	glEnableVertexAttribArray(0);
	gl_check("setup");

	run_steps();

	glReadPixels(2, 2, 1, 1, GL_RGBA, GL_UNSIGNED_BYTE, p);
	gl_check("glReadPixels");
	printf("pixel 2 2: %d %d %d %d\n", p[0], p[1], p[2], p[3]);
	printf("glError 0\n");
	return 0;
}
