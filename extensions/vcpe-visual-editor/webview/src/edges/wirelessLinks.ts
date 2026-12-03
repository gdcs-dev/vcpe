import { radioMedia, type ManifestModel } from '../yaml/parse';

/** A station radio that can join an AP's VAP: same medium and profile. */
export interface WirelessLink {
  station: string; stationRadio: string;
  accessPoint: string; apRadio: string; slot: number;
  medium: string; network: string;
}

/**
 * A unique edge ID for a link. Names may contain "-", so joining them with it
 * is ambiguous (client-a/wifi vs client/a-wifi); a JSON array is not.
 */
export function wirelessLinkId(link: WirelessLink): string {
  return 'wireless:' + JSON.stringify([link.station, link.stationRadio, link.accessPoint, link.apRadio, link.slot]);
}

/**
 * Every station-to-VAP link the manifest allows. A fixed station links to the
 * VAP on its medium; a roaming station links to each candidate VAP on any of
 * its roaming media.
 */
export function wirelessLinks(model: ManifestModel): WirelessLink[] {
  const links: WirelessLink[] = [];
  for (const station of model.spec.services) {
    for (const radio of station.radios ?? []) {
      if (radio.mode !== 'station') continue;
      const media = radioMedia(radio);
      for (const accessPoint of model.spec.services) {
        for (const ap of accessPoint.radios ?? []) {
          if (ap.mode !== 'ap' || !media.includes(ap.medium)) continue;
          const vap = ap.vaps?.find(item => item.network === radio.network);
          if (!vap) continue;
          links.push({
            station: station.name, stationRadio: radio.name,
            accessPoint: accessPoint.name, apRadio: ap.name, slot: vap.slot,
            medium: ap.medium, network: vap.network,
          });
        }
      }
    }
  }
  return links;
}
