/** Shared “Show beta” control for Gallery, Studio palette and Home. */
export function ShowBetaToggle({
  showBeta,
  onChange,
  id = 'show-beta',
}: {
  showBeta: boolean;
  onChange: (on: boolean) => void;
  id?: string;
}) {
  return (
    <label className="pg-check pg-show-beta" htmlFor={id}>
      <input
        id={id}
        type="checkbox"
        checked={showBeta}
        data-testid="show-beta"
        onChange={(e) => onChange(e.target.checked)}
      />
      Show beta
    </label>
  );
}
