// Vigilum: small progressive enhancements. Everything works without it.
document.addEventListener("DOMContentLoaded", () => {
  // On narrow screens the feed list starts collapsed above the articles.
  if (window.matchMedia("(max-width: 52rem)").matches) {
    document.querySelectorAll("details.sidebar-box").forEach((d) => d.removeAttribute("open"));
  }
});
