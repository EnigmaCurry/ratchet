void main() {
    vec4 ratchetColor = vec4(0.0, 0.0, 0.0, 1.0);
    mainImage(ratchetColor, gl_FragCoord.xy);
    ratchetFragColor = vec4(ratchetColor.rgb, 1.0);
}
