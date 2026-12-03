import { describe, it, expect } from 'vitest';
import { readFileSync } from 'fs';
import { resolve } from 'path';
import { parse, validateWireless } from '../yaml/parse';
import { wirelessLinks, wirelessLinkId, type WirelessLink } from './wirelessLinks';

// __dirname = .../extensions/vcpe-visual-editor/webview/src/edges/ → 5 levels up is the repo root.
const manifest = (name: string) => {
  const result = parse(readFileSync(resolve(__dirname, '../../../../../manifests/dev', name), 'utf8'));
  if ('error' in result) throw new Error(result.error);
  return result.model;
};

describe('wireless links', () => {
  it('links a roaming station to an AP on each of its media', () => {
    const model = manifest('mesh-roaming.yaml');
    const station = model.spec.services.find(service => service.name === 'station');
    expect(station?.radios?.[0].roaming?.media).toEqual(['root-access', 'remote-access']);
    expect(validateWireless(model)).toBeNull();

    const links = wirelessLinks(model);
    expect(links.filter(link => link.station === 'station').map(link => `${link.accessPoint}/${link.medium}`))
      .toEqual(['root/root-access', 'remote/remote-access']);
    // A fixed station still links only to the AP on its own medium.
    expect(links.filter(link => link.station === 'remote-probe').map(link => link.accessPoint)).toEqual(['remote']);
  });

  it('flags roaming rules the control plane enforces', () => {
    const model = manifest('mesh-roaming.yaml');
    const radio = model.spec.services.find(service => service.name === 'station')!.radios![0];
    radio.roaming!.media = ['root-access'];
    expect(validateWireless(model)).toContain('at least two AP VAPs');
    radio.roaming!.media = ['root-access', 'root-access'];
    expect(validateWireless(model)).toContain('repeats a roaming medium');
    radio.roaming!.media = ['root-access', 'remote-access'];
    radio.medium = 'root-access';
    expect(validateWireless(model)).toContain('cannot combine');
  });

  it('gives distinct service/radio pairs distinct edge IDs', () => {
    const link = (station: string, stationRadio: string): WirelessLink => ({
      station, stationRadio, accessPoint: 'gateway', apRadio: 'ap', slot: 0, medium: 'rf24', network: 'home',
    });
    expect(wirelessLinkId(link('client-a', 'wifi'))).not.toBe(wirelessLinkId(link('client', 'a-wifi')));
    const ids = wirelessLinks(manifest('mesh-roaming.yaml')).map(wirelessLinkId);
    expect(new Set(ids).size).toBe(ids.length);
  });

  it('keeps fixed-medium links on the tri-band manifest', () => {
    const links = wirelessLinks(manifest('wireless.yaml'));
    expect(links.length).toBeGreaterThan(0);
    expect(links.every(link => link.accessPoint === 'gateway')).toBe(true);
  });
});
