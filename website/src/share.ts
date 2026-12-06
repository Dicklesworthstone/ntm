/**
 * What each share card says, apart from src/stills.ts (which draws the cards in a browser), so that the alt
 * text src/build.ts gives a card names the numbers the card shows.
 */
import { facts } from "./data";
import type { Chapter } from "./parts";

/** The two of a chapter's numbers its card shows, by their place in the chapter's `facts`. */
const PICK: Record<string, [number, number]> = {
  spawn: [0, 3],
  watch: [0, 2],
  send: [0, 3],
  assign: [0, 1],
  protect: [0, 1],
  recover: [0, 1],
  automate: [0, 1],
  ensembles: [0, 3],
  tmux: [0, 2],
};

export const cardFacts = (c: Chapter): [string, string][] => (PICK[c.id] ?? [0, 1]).map((i) => c.facts[i]!);

/** The home card's two numbers. */
export const homeFacts = (): [string, string][] => [
  [String(facts.harnesses.length), "agent CLIs, working as one team"],
  [String(facts.robot.commands.length), "robot commands, one JSON envelope"],
];
