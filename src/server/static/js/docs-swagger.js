window.addEventListener("DOMContentLoaded", () => {
  window.SwaggerUIBundle({
    url: "/api/v1/server/swagger",
    dom_id: "#swagger-ui",
    deepLinking: false,
    validatorUrl: null,
    presets: [window.SwaggerUIBundle.presets.apis, window.SwaggerUIStandalonePreset],
    layout: "StandaloneLayout",
    onComplete: () => {
      window.__swaggerReady = true;
    },
  });
  const root = document.getElementById("swagger-ui");
  const applyAccessibility = () => {
    const label = document.getElementById("swagger-ui-heading")?.textContent.trim();
    for (const control of root.querySelectorAll("#servers, #download-url-input")) {
      if (label && !control.getAttribute("aria-label") && !control.getAttribute("aria-labelledby")) {
        control.setAttribute("aria-label", label);
      }
    }
    root.querySelectorAll("h1").forEach((heading) => {
      const replacement = document.createElement("h2");
      for (const attribute of heading.attributes) replacement.setAttribute(attribute.name, attribute.value);
      replacement.replaceChildren(...heading.childNodes);
      heading.replaceWith(replacement);
    });
    root.querySelectorAll("a[href]").forEach((link) => {
      if (link.textContent.trim() || link.getAttribute("aria-label")) return;
      const label = link.getAttribute("title") || link.querySelector("[aria-label]")?.getAttribute("aria-label");
      if (label) link.setAttribute("aria-label", label);
    });
  };
  new MutationObserver(applyAccessibility).observe(root, { childList: true, subtree: true });
  applyAccessibility();
});
