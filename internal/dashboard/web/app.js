document.addEventListener("submit", (event) => {
  const requirement = event.submitter?.dataset.confirm ?? event.target.dataset.confirm;
  if (!requirement) return;
  const workflow = event.submitter?.value === "enqueue"
    ? event.target.elements.namedItem("workflow")?.value
    : "";
  if (!window.confirm(workflow ? requirement + "\n\n起動先　" + workflow : requirement)) {
    event.preventDefault();
  }
});
