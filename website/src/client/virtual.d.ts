declare module "virtual:figures" {
  export const figures: Record<string, () => Promise<{ default: (el: HTMLElement) => void }>>;
}
