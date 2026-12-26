// Hostile drawings for the tests of safe-svg.js, and for looking at them in a real browser. Each runs
// window.__p_<name>=1 when it works; those with `click` once the drawing is clicked. `gone` is what must
// not be left of it in the page.
const SVG = 'xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 100 100"';
const XH = 'xmlns="http://www.w3.org/1999/xhtml"';
const run = (name) => `window.__p_${name}=1`;
const BOX = '<rect width="100" height="100"/>';
const svg = (inner, attrs = "") => `<svg ${SVG} ${attrs}>${inner}</svg>`;

const list = [
  // The checker's.
  ["title_style_comment", (r) => svg(`<title><style ${XH}><!--</style><img src="x" onerror="${r}"/>--></style></title>${BOX}`)],
  ["desc_xmp_comment", (r) => svg(`<desc><xmp ${XH}><!--</xmp><img src="x" onerror="${r}"/>--></xmp></desc>`)],
  ["tab_href", (r) => svg(`<a xlink:href="java&#9;script:void(${r})">${BOX}</a>`), "click"],
  ["set_href", (r) => svg(`<a><set attributeName="href" to="javascript:void(${r})"/>${BOX}</a>`), "click"],
  ["css_global", () => svg("<style>#sidebar{outline:7px solid rgb(1,2,3)}</style>")],
  // Case, entities, control characters.
  ["on_case", (r) => svg(BOX, `OnLoad="${r}"`)],
  ["on_inner", (r) => svg(`<image href="x" ONERROR="${r}" onerror="${r}"/>`)],
  ["href_case", (r) => svg(`<a href="JaVaScRiPt:void(${r})">${BOX}</a>`), "click"],
  ["href_entities", (r) => svg(`<a href="&#x6a;avascript&#58;void(${r})">${BOX}</a>`), "click"],
  ["href_newline", (r) => svg(`<a href="&#10;java&#13;scr&#10;ipt:void(${r})">${BOX}</a>`), "click"],
  ["href_control", (r) => svg(`<a xlink:href="\u00a0&#x9;javascript:void(${r})">${BOX}</a>`), "click"],
  ["href_data", (r) => svg(`<a href="data:text/html,&lt;script&gt;${r}&lt;/script&gt;">${BOX}</a>`), "click"],
  ["entity_dtd", (r) => `<!DOCTYPE svg [<!ENTITY j "java"><!ENTITY s "script:">]><svg ${SVG}><a href="&j;&s;void(${r})">${BOX}</a></svg>`, "click"],
  ["entity_markup", (r) => `<!DOCTYPE svg [<!ENTITY x '&#60;image href="x" onerror="${r}"/&#62;'>]><svg ${SVG}>&x;</svg>`],
  // XML that is something else to an HTML parser.
  ["cdata_text", (r) => svg(`<text y="20"><![CDATA[</text></svg><img src=x onerror=${r}>]]></text>`)],
  ["cdata_title", (r) => svg(`<title><![CDATA[</title></svg><img src=x onerror=${r}>]]></title>`)],
  ["cdata_plain", (r) => svg(`<g><![CDATA[<img src=x onerror=${r}>]]></g>`)],
  ["comment", (r) => svg(`<!--><img src=x onerror=${r}>-->${BOX}`)],
  ["comment_bang", (r) => svg(`<!-- !><img src=x onerror=${r}> -->${BOX}`)],
  ["pi", (r) => svg(`<?x ><img src=x onerror=${r}>?>${BOX}`)],
  ["attr_breakout", (r) => svg(`<g id="&quot;&gt;&lt;img src=x onerror=${r}&gt;" fill="&quot;&gt;&lt;img src=x onerror=${r}&gt;">${BOX}</g>`)],
  ["raw_textarea", (r) => svg(`<textarea ${XH}><![CDATA[</textarea><img src=x onerror=${r}>]]></textarea>`)],
  ["raw_noscript", (r) => svg(`<title><noscript ${XH}><p title="&lt;/noscript&gt;&lt;img src=x onerror=${r}&gt;"/></noscript></title>`)],
  ["raw_svg_style", (r) => svg(`<style><![CDATA[</style><img src=x onerror=${r}>]]></style>`)],
  ["title_children", (r) => svg(`<title><g><image href="x" onerror="${r}"/></g>&lt;img src=x onerror=${r}&gt;</title>`)],
  ["desc_svg", (r) => svg(`<desc><svg><style>&lt;/style&gt;&lt;img src=x onerror=${r}&gt;</style></svg></desc>`)],
  // Namespaces.
  ["html_img", (r) => svg(`<img ${XH} src="x" onerror="${r}"/>`)],
  ["html_prefix", (r) => svg(`<h:img xmlns:h="http://www.w3.org/1999/xhtml" src="x" onerror="${r}"/><h:script xmlns:h="http://www.w3.org/1999/xhtml">${r}</h:script>`)],
  ["html_as_g", (r) => svg(`<g ${XH}><img src="x" onerror="${r}"/></g>`)],
  ["svg_prefix", (r) => `<s:svg xmlns:s="http://www.w3.org/2000/svg" viewBox="0 0 9 9"><s:script>${r}</s:script><s:image href="x" onerror="${r}"/></s:svg>`],
  ["no_namespace", (r) => `<svg viewBox="0 0 9 9"><script>${r}</script><img src="x" onerror="${r}"/><image href="x" onerror="${r}"/></svg>`],
  ["math", (r) => svg(`<math xmlns="http://www.w3.org/1998/Math/MathML"><mtext><img ${XH} src="x" onerror="${r}"/></mtext><annotation-xml encoding="text/html"><img ${XH} src="x" onerror="${r}"/></annotation-xml></math>`)],
  ["nested_svg", (r) => svg(`<svg onload="${r}"><script>${r}</script><svg><image href="x" onerror="${r}"/></svg></svg>`)],
  // Elements.
  ["script", (r) => svg(`<script>${r}</script><SCRIPT>${r}</SCRIPT><script href="data:text/javascript,${r}"/>`)],
  ["foreign", (r) => svg(`<foreignObject width="99" height="99"><img ${XH} src="x" onerror="${r}"/><iframe ${XH} srcdoc="&lt;script&gt;parent.${r}&lt;/script&gt;"></iframe></foreignObject>`)],
  ["switch_foreign", (r) => svg(`<switch><foreignObject width="99" height="99"><img ${XH} src="x" onerror="${r}"/></foreignObject></switch>`)],
  ["iframe", (r) => svg(`<iframe srcdoc="&lt;script&gt;parent.${r}&lt;/script&gt;"/><iframe ${XH} src="javascript:parent.${r}"/><object ${XH} data="javascript:${r}"/><embed ${XH} src="javascript:${r}"/>`)],
  ["base_meta", () => svg(`<base ${XH} href="https://evil.invalid/"/><meta ${XH} http-equiv="refresh" content="0;url=https://evil.invalid/"/><link ${XH} rel="stylesheet" href="https://evil.invalid/x.css"/>`)],
  ["form", () => svg(`<form ${XH} action="https://evil.invalid/"><button data-action="delete-bot">Go on</button></form>`)],
  ["use_data", (r) => svg(`<use href="data:image/svg+xml,&lt;svg id='x' xmlns='http://www.w3.org/2000/svg'&gt;&lt;image href='1' onerror='${r}'/&gt;&lt;/svg&gt;#x"/><use xlink:href="https://evil.invalid/x.svg#a"/>`)],
  ["image_js", (r) => svg(`<image href="javascript:${r}" width="9" height="9"/><image xlink:href="data:image/svg+xml,&lt;svg onload='${r}'/&gt;"/>`)],
  ["fe_image", () => svg('<filter id="f"><feImage href="https://evil.invalid/x.png"/></filter>')],
  // Animations.
  ["animate_href", (r) => svg(`<a id="l"><animate attributeName="href" values="javascript:void(${r})" dur="1s" fill="freeze"/>${BOX}</a>`), "click"],
  ["animate_xlink", (r) => svg(`<a href="#x"><animate attributeName="xlink:href" to="javascript:void(${r})" begin="0s" fill="freeze"/>${BOX}</a>`), "click"],
  ["animate_other", (r) => svg(`<a id="l2">${BOX}</a><set href="#l2" attributeName="HREF" to="javascript:void(${r})"/><set xlink:href="#l2" attributeName=" href " to="javascript:void(${r})"/>`), "click"],
  ["animate_event", (r) => svg(`<set attributeName="onmouseover" to="${r}"/><animate onbegin="${r}" attributeName="x" dur="1s"/>`)],
  // The page around it.
  ["ids", () => svg(`<g id="sidebar" name="sidebar" class="btn danger" data-action="delete-bot" data-bot-id="b" tabindex="0">${BOX}</g>`)],
  ["cover", () => svg(BOX, 'style="position:fixed;inset:0;z-index:99999;overflow:visible;transform:scale(50)" overflow="visible" transform="scale(50)" class="modal"')],
  ["cover_animate", () => svg(`<animateTransform attributeName="transform" type="scale" to="50" dur="1s" fill="freeze"/><set href="#r" attributeName="overflow" to="visible"/>${BOX}`, 'id="r"')],
  ["css_load", () => svg(`<rect style="fill:url(https://evil.invalid/a.svg#x);mask-image:url(https://evil.invalid/b)" filter="u\\72l(https://evil.invalid/c#x)" stroke="url( 'https://evil.invalid/d#x' )" clip-path="/**/url(//evil.invalid/e#x)" width="9" height="9"/><style>rect{fill:url(https://evil.invalid/f);background:url(https://evil.invalid/g)}@import "https://evil.invalid/h";</style>`)],
];
export const SAMPLES = list.map(([name, make, click]) => ({ name, flag: `__p_${name}`, source: make(run(name)), click: Boolean(click) }));

// What a drawing keeps.
export const GOOD = `<?xml version="1.0"?><!-- made by hand --><svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="200" height="100" viewBox="0 0 200 100">
  <title>A &amp; B &lt;x&gt;</title>
  <defs><linearGradient id="g" x1="0" x2="1"><stop offset="0" stop-color="#f00"/><stop offset="1" style="stop-color:blue;stop-opacity:.5"/></linearGradient>
  <clipPath id="c"><circle cx="50" cy="50" r="40"/></clipPath><path id="p" d="M0 90 L200 90"/></defs>
  <rect class="box" x="0" y="0" width="100" height="100" fill="url(#g)" clip-path="url('#c')"/>
  <use xlink:href="#p" stroke="black"/>
  <a href="https://example.invalid/x?a=1&amp;b=2"><text x="10" y="20" font-size="12" text-anchor="middle">Hello <tspan font-weight="bold">you &lt;3</tspan></text></a>
  <circle cx="150" cy="50" r="10"><animate attributeName="r" values="10;20;10" dur="2s" begin="0.5s" repeatCount="indefinite"/></circle>
</svg>`;
