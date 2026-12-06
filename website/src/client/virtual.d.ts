declare module "virtual:figures" {
  export const figures: Record<string, () => Promise<{ default: (el: HTMLElement) => void }>>;
}
declare module "virtual:theater" {
  const samples: import("../figures/_theater-view").Theater;
  export default samples;
}
