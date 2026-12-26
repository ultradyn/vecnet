/** How many long turn texts the launcher makes into bytes and uploads at once.
 * Each takes its size several times over, and all sessions share the memory. */
const PLACES = 2;
export interface UploadPlace {
  readonly open: boolean;
  /** Resolves when the place opens, and when it is left before that. */
  readonly ready: Promise<void>;
  leave(): void;
}
/** One for the whole launcher: the places open in the order of the calls. */
export interface UploadGate { enter(): UploadPlace }
export function createUploadGate(): UploadGate {
  const line: (() => void)[] = [];
  let taken = 0;
  const next = () => { while (taken < PLACES && line.length) line.shift()!(); };
  return {
    enter() {
      let state: 'waiting' | 'open' | 'left' = 'waiting', tell!: () => void;
      const ready = new Promise<void>(resolve => { tell = resolve; });
      const open = () => { state = 'open'; taken++; tell(); };
      line.push(open); next();
      return {
        get open() { return state === 'open'; }, ready,
        leave() {
          if (state === 'left') return;
          if (state === 'open') taken--; else line.splice(line.indexOf(open), 1);
          state = 'left'; tell(); next();
        },
      };
    },
  };
}
