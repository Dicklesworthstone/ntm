/** A command marked up so it wraps only between words: browsers would otherwise break `--omp=1` after its hyphens.
 *  Takes escaped text; a word longer than a phone line (a URL) stays breakable. Used by the build and the page. */
export const words = (escaped: string) =>
  escaped
    .split(" ")
    .map((w) => (w.length > 26 ? w : `<span class="w">${w}</span>`))
    .join(" ");
