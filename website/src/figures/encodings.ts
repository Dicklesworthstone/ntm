import { $, embedded, segmented } from "./lib";

interface Enc {
  label: string;
  json: string;
  toon: string;
  jt: number;
  tt: number;
}

export default function mount(root: HTMLElement) {
  const enc = embedded<Enc[]>(root, "enc");
  const out = $("[data-out]", root);
  let i = 0;
  let fmt = "json";
  function draw() {
    const e = enc[i]!;
    out.textContent = fmt === "json" ? e.json : e.toon;
    $("[data-jt]", root).textContent = String(e.jt);
    $("[data-tt]", root).textContent = String(e.tt);
    $("[data-save]", root).textContent = `${Math.round((1 - e.tt / e.jt) * 100)}%`;
    root.querySelector(".enc-meter")!.setAttribute("data-fmt", fmt);
  }
  segmented(root, "env", (v) => {
    i = Number(v);
    draw();
  });
  segmented(root, "fmt", (v) => {
    fmt = v;
    draw();
  });
  draw();
}
