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
 * Usage: triangle [clear|scene]. The argument clear skips the triangle. The argument scene
 * draws the scene of draw_scene and prints its pixels.
 * The program prints the renderer, the version, and five pixels.
 * It exits with 1 on an EGL error, a GL error, or a shader error.
 */

#include <EGL/egl.h>
#include <EGL/eglext.h>
#include <GLES2/gl2.h>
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

int main(int argc, char **argv) {
	int clear_only = 0;
	int scene_only = 0;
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
	} else if (argc != 1) {
		fprintf(stderr, "usage: triangle [clear|scene]\n");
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
	if (scene_only) {
		glClearColor(0.0f, 0.0f, 0.0f, 1.0f);
	} else {
		glClearColor(0.2f, 0.4f, 0.6f, 1.0f);
	}
	glClear(GL_COLOR_BUFFER_BIT);
	gl_check("clear");

	if (scene_only) {
		draw_scene();
	} else if (!clear_only) {
		draw_triangle();
	}

	if (scene_only) {
		print_scene_pixels();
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
