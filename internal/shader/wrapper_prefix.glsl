#version 300 es
#line 1 2
// Ratchet shader wrapper (prefix). The bot's file is inserted after this
// prefix and before wrapper_suffix.glsl. See docs/design.md, "Shaders".
precision highp float;
precision highp int;
uniform vec3 iResolution;  // viewport in pixels (width, height, 1.0)
uniform float iTime;       // seconds
uniform float iTimeDelta;  // seconds per frame (1/60)
uniform float iFrameRate;  // frames per second (60)
uniform int iFrame;        // round(iTime * 60)
uniform vec4 iMouse;       // always zero when rendered by a bot tool
uniform vec4 iDate;        // (2000, 0, 1, iTime): fixed date, seconds = iTime
out vec4 ratchetFragColor;
