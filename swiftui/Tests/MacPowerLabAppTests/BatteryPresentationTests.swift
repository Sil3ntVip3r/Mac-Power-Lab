import Foundation
import XCTest
@testable import MacPowerLabApp

final class BatteryPresentationTests: XCTestCase {
    private func decodeBattery(_ json: String) throws -> BatterySample {
        try JSONDecoder().decode(BatterySample.self, from: Data(json.utf8))
    }

    func testAvailableZerosDecodeAndFormatAsNumbers() throws {
        let battery = try decodeBattery(#"{"current_a":0,"net_w":0,"cell_voltage_delta_mv":0}"#)
        XCTAssertEqual(battery.currentA, 0)
        XCTAssertEqual(battery.netW, 0)
        XCTAssertEqual(battery.cellVoltageDeltaMV, 0)
        XCTAssertEqual(MPLFormat.amps(battery.currentA), "0.000 A")
        XCTAssertEqual(MPLFormat.watts(battery.netW), "0.00 W")
        XCTAssertEqual(MPLFormat.millivolts(battery.cellVoltageDeltaMV), "0.0 mV")
    }

    func testHistoricalMissingAndExplicitNullMeasurementsRemainUnavailable() throws {
        for json in [#"{"charging":false}"#,
                     #"{"current_a":null,"net_w":null,"cell_voltage_delta_mv":null}"#] {
            let battery = try decodeBattery(json)
            XCTAssertNil(battery.currentA)
            XCTAssertNil(battery.netW)
            XCTAssertNil(battery.cellVoltageDeltaMV)
            XCTAssertEqual(MPLFormat.amps(battery.currentA), "n/a")
            XCTAssertEqual(MPLFormat.watts(battery.netW), "n/a")
            XCTAssertEqual(MPLFormat.millivolts(battery.cellVoltageDeltaMV), "n/a")
        }
    }

    func testFiniteSignedFormattingRemainsUnchanged() {
        XCTAssertEqual(MPLFormat.amps(1.25), "1.250 A")
        XCTAssertEqual(MPLFormat.amps(-1.25), "-1.250 A")
        XCTAssertEqual(MPLFormat.watts(1.25), "1.25 W")
        XCTAssertEqual(MPLFormat.watts(-1.25), "-1.25 W")
        XCTAssertEqual(MPLFormat.millivolts(1.25), "1.2 mV")
        XCTAssertEqual(MPLFormat.millivolts(-1.25), "-1.2 mV")
    }

    func testInvalidMeasurementTypesAreRejected() {
        for field in ["current_a", "net_w", "cell_voltage_delta_mv"] {
            for value in [#""invalid""#, "true", "{}", "[]"] {
                XCTAssertThrowsError(try decodeBattery("{\"\(field)\":\(value)}"))
            }
        }
    }

    func testFlowSubtitleFollowsSignedMeasurementInsteadOfChargingFlag() throws {
        let cases: [(String, String)] = [
            (#"{"net_w":2.5,"charging":false}"#, "Battery accepting energy"),
            (#"{"net_w":-2.5,"charging":true}"#, "Battery supplying energy"),
            (#"{"net_w":0,"charging":false}"#, "No net battery flow"),
            (#"{"net_w":-0.0,"charging":true}"#, "No net battery flow"),
            (#"{"charging":false}"#, "Battery flow unavailable"),
            (#"{"charging":true}"#, "Battery flow unavailable"),
            (#"{"net_w":null}"#, "Battery flow unavailable"),
        ]
        for (json, expected) in cases {
            XCTAssertEqual(try decodeBattery(json).flowSubtitle, expected, json)
        }
    }

    func testNonfiniteMeasurementsAreNotPresentedAsNumbersOrDirection() throws {
        let decoder = JSONDecoder()
        decoder.nonConformingFloatDecodingStrategy = .convertFromString(
            positiveInfinity: "Infinity", negativeInfinity: "-Infinity", nan: "NaN"
        )
        for value in ["NaN", "Infinity", "-Infinity"] {
            // Normal wire decoding rejects these strings. Inject them only to
            // exercise the consumer's defensive finite-value presentation.
            let json = "{\"current_a\":\"\(value)\",\"net_w\":\"\(value)\",\"cell_voltage_delta_mv\":\"\(value)\"}"
            XCTAssertThrowsError(try decodeBattery(json))
            let battery = try decoder.decode(BatterySample.self, from: Data(json.utf8))
            XCTAssertEqual(battery.flowSubtitle, "Battery flow unavailable")
            XCTAssertEqual(MPLFormat.amps(battery.currentA), "n/a")
            XCTAssertEqual(MPLFormat.watts(battery.netW), "n/a")
            XCTAssertEqual(MPLFormat.millivolts(battery.cellVoltageDeltaMV), "n/a")
        }
    }

    func testRealGoSerializedSamplesPreserveAvailabilityThroughSwiftConsumer() throws {
        struct Fixture: Decodable {
            let name: String
            let sample: PowerSample
            let currentAvailable: Bool
            let netAvailable: Bool
            let deltaAvailable: Bool
            let expectedDeltaMV: Double
        }
        guard let path = ProcessInfo.processInfo.environment["MPL_BATTERY_PRESENTATION_FIXTURES"] else {
            throw XCTSkip("Set MPL_BATTERY_PRESENTATION_FIXTURES to the real Go serialization fixtures")
        }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601 // Matches the production API client.
        let fixtures = try decoder.decode([Fixture].self, from: Data(contentsOf: URL(fileURLWithPath: path)))
        XCTAssertFalse(fixtures.isEmpty)
        let requiredCellCases: Set<String> = [
            "single_root_cell", "single_root_cell_with_invalid", "single_root_cell_with_nonfinite",
            "single_bank_cell", "single_bank_cell_with_invalid", "single_bank_cell_with_nonfinite",
            "available_zero", "bank_equal_cells", "root_unequal_cells", "bank_unequal_cells",
            "physical_zero", "virtual_zero", "positive", "negative",
            "missing", "invalid_cells", "bank_invalid_cells",
        ]
        XCTAssertTrue(requiredCellCases.isSubset(of: Set(fixtures.map(\.name))),
                      "Go fixtures must include the cell-delta availability regression cases")
        for fixture in fixtures {
            let battery = fixture.sample.battery
            let expectedC = ["physical_zero": "0.0 °C", "negative": "-1.0 °C", "positive": "27.0 °C"]
            XCTAssertEqual(MPLFormat.celsius(battery.temperatureC), expectedC[fixture.name] ?? "n/a", fixture.name)
            XCTAssertEqual(MPLFormat.celsius(battery.virtualTemperatureC), fixture.name == "virtual_zero" ? "0.0 °C" : "n/a")
            XCTAssertEqual(MPLFormat.temperatureTrend(fixture.sample.thermal.batteryTrendCPerMin),
                           fixture.name == "physical_zero" ? "0.00 °C/min" : "n/a")
            if fixture.name == "physical_zero" {
                XCTAssertEqual(battery.temperatureRaw, 2731.5)
                XCTAssertEqual(MPLFormat.fahrenheit(battery.temperatureF), "32.0 °F")
            } else if expectedC[fixture.name] == nil {
                XCTAssertNil(battery.temperatureF)
                XCTAssertNil(battery.temperatureRaw)
            }
            XCTAssertEqual(battery.currentA, fixture.currentAvailable ? 0 : nil, fixture.name)
            XCTAssertEqual(battery.netW, fixture.netAvailable ? 0 : nil, fixture.name)
            XCTAssertEqual(battery.cellVoltageDeltaMV, fixture.deltaAvailable ? fixture.expectedDeltaMV : nil, fixture.name)
            XCTAssertEqual(MPLFormat.amps(battery.currentA), fixture.currentAvailable ? "0.000 A" : "n/a", fixture.name)
            XCTAssertEqual(MPLFormat.watts(battery.netW), fixture.netAvailable ? "0.00 W" : "n/a", fixture.name)
            XCTAssertEqual(MPLFormat.millivolts(battery.cellVoltageDeltaMV), fixture.deltaAvailable ? String(format: "%.1f mV", fixture.expectedDeltaMV) : "n/a", fixture.name)
            XCTAssertEqual(battery.flowSubtitle, fixture.netAvailable ? "No net battery flow" : "Battery flow unavailable", fixture.name)
        }
    }
}
