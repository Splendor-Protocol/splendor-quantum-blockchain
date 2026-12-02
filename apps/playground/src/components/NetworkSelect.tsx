import { useNetworkSwitch } from '@splendor/connect-react';
import type { NetworkId } from '@splendor/dapp-spec';
import { PLAYGROUND_NETWORKS } from '../config';
import { useConfirm } from './ConfirmDialog';

/** Switches the live wallet provider's network (persisted by the provider). */
export function NetworkSelect() {
  const { networkId, switchNetwork, switching } = useNetworkSwitch();
  const [dialog, confirm] = useConfirm();

  const onChange = async (next: NetworkId) => {
    if (next === networkId) return;
    if (next === 'mainnet') {
      const ok = await confirm({
        title: 'Switch wallet to mainnet?',
        message:
          'Mainnet uses real SPLD. Studio Live mode and any connected wallet actions on this network spend real funds. Prefer testnet while building.',
        confirmLabel: 'Use mainnet',
      });
      if (!ok) return;
    }
    void switchNetwork(next);
  };

  return (
    <>
      {dialog}
      <label className="pg-network">
        <span className="pg-sr-only">Network</span>
        <select
          aria-label="Network"
          value={networkId}
          disabled={switching}
          data-testid="shell-network"
          onChange={(e) => void onChange(e.target.value as NetworkId)}
        >
          {PLAYGROUND_NETWORKS.map((n) => (
            <option key={n.id} value={n.id}>
              {n.label}
            </option>
          ))}
        </select>
      </label>
    </>
  );
}
