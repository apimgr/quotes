window.addEventListener("DOMContentLoaded", () => {
  const fetcher = (params) =>
    fetch("/api/v1/server/graphql", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(params),
    }).then((response) => response.json());
  const root = window.ReactDOM.createRoot(document.getElementById("graphiql"));
  root.render(window.React.createElement(window.GraphiQL, { fetcher }));
  const container = document.getElementById("graphiql");
  const applyAccessibility = () => {
    container.querySelectorAll("textarea").forEach((textarea) => {
      if (textarea.getAttribute("aria-label") || textarea.getAttribute("aria-labelledby")) return;
      textarea.setAttribute(
        "aria-label",
        textarea.readOnly ? container.dataset.resultLabel : container.dataset.editorLabel,
      );
    });
    container.querySelectorAll(".CodeMirror-scroll").forEach((region) => {
      region.tabIndex = 0;
    });
  };
  new MutationObserver(applyAccessibility).observe(container, { childList: true, subtree: true });
  applyAccessibility();
});
